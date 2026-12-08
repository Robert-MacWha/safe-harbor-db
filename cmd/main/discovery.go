package main

import (
	"SHDB/pkg/cantina"
	"SHDB/pkg/config"
	"SHDB/pkg/firebase"
	"SHDB/pkg/telegram"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/joho/godotenv"
	"github.com/urfave/cli/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const discoveryMaxWindows = 1600

func runCheckNewAdoptions(cCtx *cli.Context) error {
	dryRun := cCtx.Bool("dry-run")
	cCtx.App.Metadata["dry-run"] = dryRun
	_ = godotenv.Load()
	protocolCol, agreementCol := getCollectionNames(cCtx)
	fClient, err := firebase.NewFirestoreClient()
	if err != nil {
		return err
	}
	defer fClient.Close()

	ctx, cancel := context.WithTimeout(cCtx.Context, 75*time.Minute)
	defer cancel()
	agreements := fClient.Collection(agreementCol)
	index := fClient.Collection(agreementCol + "_registrations")
	cursors := fClient.Collection(agreementCol + "_cursors")
	entities := fClient.Collection(agreementCol + "_adopters")

	var failures error
	scans := make(chan error, len(config.DiscoveryRegistries))
	for _, registry := range config.DiscoveryRegistries {
		go func(registry config.Registry) {
			scanCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
			defer cancel()
			err := scanRegistry(scanCtx, fClient, cursors, index, entities, registry, dryRun)
			if err != nil {
				err = fmt.Errorf("eip155:%d registry v%d %s: %w", registry.Chain, registry.Version, registry.Address, err)
			}
			scans <- err
		}(registry)
	}
	for range config.DiscoveryRegistries {
		failures = errors.Join(failures, <-scans)
	}

	docs, err := agreements.Documents(ctx).GetAll()
	if err != nil {
		return errors.Join(failures, fmt.Errorf("read published agreements: %w", err))
	}
	listings, err := fClient.Collection(protocolCol).Documents(ctx).GetAll()
	if err != nil {
		return errors.Join(failures, err)
	}
	referenced := make(map[string]bool)
	for _, listing := range listings {
		if ref, ok := listing.Data()["safeHarborAgreement"].(*firestore.DocumentRef); ok {
			referenced[ref.Path] = true
		}
	}
	var published []map[string]any
	for _, doc := range docs {
		if referenced[doc.Ref.Path] {
			published = append(published, doc.Data())
		}
	}
	failures = errors.Join(failures, notifyPending(ctx, fClient, index, published, dryRun))
	failures = errors.Join(failures, notifyCantina(docs, dryRun))
	return failures
}

func scanRegistry(ctx context.Context, db *firestore.Client, cursors, index, entities *firestore.CollectionRef, registry config.Registry, dryRun bool) (scanErr error) {
	client, err := checkedChainClient(ctx, registry.Chain, false)
	if err != nil {
		return err
	}
	defer client.Close()

	head, err := stableBlock(ctx, client)
	if err != nil {
		return err
	}

	cursor := cursors.Doc(registryCursorID(registry))
	start := registry.FirstBlock
	tip := head.Number.Uint64()
	width := uint64(10000)
	snap, err := cursor.Get(ctx)
	switch {
	case err == nil:
		var saved struct {
			NextBlock int64 `firestore:"nextBlock"`
			Window    int64 `firestore:"window"`
		}
		if err := snap.DataTo(&saved); err != nil {
			return err
		}
		if saved.NextBlock < int64(registry.FirstBlock) {
			return fmt.Errorf("invalid saved cursor %d", saved.NextBlock)
		}
		start = uint64(saved.NextBlock)
		if saved.Window > 0 && saved.Window <= int64(width) {
			width = uint64(saved.Window)
		}
	case status.Code(err) != codes.NotFound:
		return err
	}
	if start > tip+1 {
		slog.Warn("RPC head is behind registry cursor", "chain", registry.Chain, "version", registry.Version, "nextBlock", start, "stableHead", tip)
		return fmt.Errorf("stable head %d is behind cursor %d", tip, start)
	}

	next := start
	defer func() {
		if dryRun || next == start {
			return
		}
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err := db.RunTransaction(saveCtx, func(ctx context.Context, tx *firestore.Transaction) error {
			doc, err := tx.Get(cursor)
			if err != nil && status.Code(err) != codes.NotFound {
				return err
			}
			if previous, ok := documentData(doc)["nextBlock"].(int64); ok && previous >= int64(next) {
				return nil
			}
			return tx.Set(cursor, map[string]any{"nextBlock": int64(next), "window": int64(width)})
		})
		scanErr = errors.Join(scanErr, err)
	}()

	for windows := 0; next <= tip && windows < discoveryMaxWindows; {
		end := min(next+width-1, tip)
		callCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
		logs, err := client.FilterLogs(callCtx, ethereum.FilterQuery{
			FromBlock: new(big.Int).SetUint64(next),
			ToBlock:   new(big.Int).SetUint64(end),
			Addresses: []common.Address{registry.Contract()},
			Topics:    [][]common.Hash{{adoptionTopics[registry.Version]}},
		})
		cancel()
		if err != nil {
			if end > next && isRangeError(err) {
				width = max(1, (end-next+1)/2)
				continue
			}
			return rpcFailure(fmt.Sprintf("get logs %d–%d", next, end), err)
		}
		for _, log := range logs {
			if log.BlockNumber < next || log.BlockNumber > end {
				return fmt.Errorf("RPC returned an adoption outside requested blocks %d–%d", next, end)
			}
			callCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
			receipt, err := validatedReceipt(callCtx, client, log.TxHash)
			var event registration
			if err == nil {
				event, err = validateRegistration(callCtx, client, receipt, log, registry)
			}
			cancel()
			if err != nil {
				return fmt.Errorf("validate %s/%d: %w", log.TxHash, log.Index, err)
			}
			if dryRun {
				fields := event.fields()
				if first := firstRegistrationDate(event); !first.IsZero() {
					fields["original_adoption_date"] = first
				}
				slog.Info("Validated registration", "id", event.ID(), "fields", fields)
				continue
			}
			if err := indexRegistration(ctx, db, index, entities, event); err != nil {
				return fmt.Errorf("persist %s: %w", event.ID(), err)
			}
		}
		next = end + 1
		windows++
	}
	slog.Info("Registry scan", "chain", registry.Chain, "version", registry.Version, "from", start, "nextBlock", next, "stableHead", tip)
	if next <= tip {
		slog.Warn("Registry catch-up will resume on the next run", "chain", registry.Chain, "version", registry.Version, "remainingBlocks", tip-next+1)
	}
	return nil
}

func isRangeError(err error) bool {
	var rpcErr rpc.Error
	message := strings.ToLower(err.Error())
	var dataErr rpc.DataError
	if errors.As(err, &dataErr) {
		if detail, ok := dataErr.ErrorData().(string); ok {
			message += " " + strings.ToLower(detail)
		}
	}
	if strings.Contains(message, "rate limit") || strings.Contains(message, "too many requests") {
		return false
	}
	if errors.As(err, &rpcErr) && rpcErr.ErrorCode() == -32005 {
		return true
	}
	for _, fragment := range []string{"block range", "range limit", "range is", "ranges over", "too many results", "response size", "query returned more"} {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}

func indexRegistration(ctx context.Context, db *firestore.Client, index, entities *firestore.CollectionRef, event registration) error {
	ref := index.Doc(event.ID())
	entity := entities.Doc(event.entityKey())
	return db.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		docs, err := tx.GetAll([]*firestore.DocumentRef{ref, entity})
		if err != nil {
			return err
		}
		if docs[0].Exists() && docs[0].Data()["adoptionEntity"] == event.entityKey() {
			if event.Migration && docs[0].Data()["migrationSourceRegistry"] == nil {
				return tx.Update(ref, []firestore.Update{{Path: "migrationSourceRegistry", Value: event.MigrationSource.Hex()}})
			}
			return nil
		}
		fields := event.fields()
		fields["notificationState"] = "pending"
		previous := docDate(docs[1])
		first := firstRegistrationDate(event, previous)
		if event.Agreement == (common.Address{}) {
			fields["withdrawal"] = true
		}
		fields["originalDateUnresolved"] = first.IsZero()
		if !first.IsZero() {
			fields["original_adoption_date"] = first
		}
		if !first.IsZero() && (previous.IsZero() || first.Before(previous)) {
			if err := updateEntityDate(tx, db, index, entity, event, first, nil, nil); err != nil {
				return err
			}
		}
		return tx.Set(ref, fields)
	})
}

type discoveryChain struct {
	client *ethclient.Client
	head   *ethtypes.Header
}

func notifyPending(ctx context.Context, db *firestore.Client, index *firestore.CollectionRef, agreements []map[string]any, dryRun bool) error {
	docs, err := index.Where("notificationState", "==", "pending").Documents(ctx).GetAll()
	if err != nil {
		return err
	}
	var failures error
	chains := make(map[int]discoveryChain)
	defer func() {
		for _, chain := range chains {
			chain.client.Close()
		}
	}()
	cursors := db.Collection(strings.TrimSuffix(index.ID, "_registrations") + "_cursors")

	for _, doc := range docs {
		data := doc.Data()
		event := indexedEvent(data)
		chain := event.Registry.Chain
		connection, ok := chains[chain]
		if !ok {
			client, err := checkedChainClient(ctx, chain, false)
			if err != nil {
				failures = errors.Join(failures, err)
				continue
			}
			head, err := stableBlock(ctx, client)
			if err != nil {
				client.Close()
				failures = errors.Join(failures, err)
				continue
			}
			connection = discoveryChain{client, head}
			chains[chain] = connection
		}
		lookup := registrationHistoryLookup(cursors, index, rpcRegistrationLookup(connection.client), true)
		state, alert, err := classifyNotification(ctx, connection, event, docDate(doc), agreements, lookup)
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("%s: %w", doc.Ref.ID, err))
			continue
		}
		if alert != "" {
			if err := sendDiscoveryAlert(alert, dryRun); err != nil {
				failures = errors.Join(failures, err)
				continue
			}
		}
		if !dryRun {
			err := db.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
				current, err := tx.Get(doc.Ref)
				if err != nil {
					return err
				}
				if current.Data()["notificationState"] != "pending" {
					return nil
				}
				if state == "needs_date_review" && !docDate(current).IsZero() {
					return nil
				}
				return tx.Update(doc.Ref, []firestore.Update{{Path: "notificationState", Value: state}})
			})
			failures = errors.Join(failures, err)
		}
	}
	return failures
}

func indexedEvent(data map[string]any) registration {
	chain, _ := data["registryChainId"].(int64)
	address, _ := data["registryAddress"].(string)
	version, _ := data["registryVersion"].(int64)
	registry := config.Registry{Chain: int(chain), Address: strings.ToLower(address), Version: int(version)}
	for _, entry := range config.DiscoveryRegistries {
		if entry.Chain == registry.Chain && entry.Address == registry.Address {
			registry = entry
			break
		}
	}
	read := func(key string) string { value, _ := data[key].(string); return value }
	index, _ := data["registryLogIndex"].(int64)
	block, _ := data["registrationBlock"].(int64)
	migration, _ := data["registryMigration"].(bool)
	return registration{
		Migration: migration, MigrationSource: common.HexToAddress(read("migrationSourceRegistry")),
		Registry: registry, Adopter: common.HexToAddress(read("registryAdopter")), Agreement: common.HexToAddress(read("agreementAddress")),
		Log: ethtypes.Log{TxHash: common.HexToHash(read("registryTransaction")), BlockHash: common.HexToHash(read("registrationBlockHash")), BlockNumber: uint64(block), Index: uint(index)},
	}
}

func classifyNotification(ctx context.Context, chain discoveryChain, event registration, date time.Time, agreements []map[string]any, lookup registrationLookup) (string, string, error) {
	if event.Registry.FirstBlock == 0 || event.Log.BlockHash == (common.Hash{}) {
		return "", "", fmt.Errorf("registration index lacks receipt provenance")
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if event.Agreement == (common.Address{}) {
		return classifyWithdrawal(callCtx, chain, event, agreements, lookup)
	}
	if event.Migration && event.MigrationSource == (common.Address{}) {
		receipt, err := validatedReceipt(callCtx, chain.client, event.Log.TxHash)
		if err != nil {
			return "", "", err
		}
		event, err = registrationFromIndexedLog(callCtx, chain.client, receipt, event.Log, event.Registry)
		if err != nil {
			return "", "", err
		}
	}
	err := requireCurrentRegistration(callCtx, chain.client, chain.head, event, lookup)
	if errors.Is(err, errHistoricalRegistration) {
		return "historical", "", nil
	}
	if errors.Is(err, errOverlappingRegistry) {
		for _, doc := range agreements {
			if matchesRegistration(doc, event) {
				return "published", "", nil
			}
		}
		return "needs_registry_review", fmt.Sprintf("Safe Harbor registration `%s` overlaps a different V3 agreement for adopter `%s`. Review both scopes.", event.ID(), event.Adopter), nil
	}
	if err != nil {
		return "", "", err
	}
	for _, doc := range agreements {
		if matchesRegistration(doc, event) {
			return "published", "", nil
		}
	}
	if date.IsZero() {
		return "needs_date_review", fmt.Sprintf("Safe Harbor registration `%s` for adopter `%s` needs original-date review.", event.ID(), event.Adopter), nil
	}
	workflow := "add_adoption.yml"
	if event.Registry.Version > 1 {
		workflow = fmt.Sprintf("add_adoption_v%d.yml", event.Registry.Version)
	}
	return "notified", fmt.Sprintf("🚨 *Current Safe Harbor registration (registry %s)*\n\n`chain=%d txhash=%s logIndex=%d`\nAdopter: `%s`\nAgreement: `%s`\n\nReview and run `%s` to publish.", event.Registry.ContractVersion(), event.Registry.Chain, event.Log.TxHash, event.Log.Index, event.Adopter, event.Agreement, workflow), nil
}

func classifyWithdrawal(ctx context.Context, chain discoveryChain, event registration, agreements []map[string]any, lookup registrationLookup) (string, string, error) {
	latest, err := lookup(ctx, event.Registry, event.Adopter, event.Log.BlockNumber, chain.head.Number.Uint64(), allLogIndices)
	if err != nil {
		return "", "", err
	}
	if latest == nil {
		return "", "", fmt.Errorf("registration index omitted the withdrawal")
	}
	previousBlock, previousIndex := precedingLogPosition(event.Log)
	prior, err := lookup(ctx, event.Registry, event.Adopter, event.Registry.FirstBlock, previousBlock, previousIndex)
	if err != nil {
		return "", "", err
	}
	if prior != nil {
		receipt, err := validatedReceipt(ctx, chain.client, prior.TxHash)
		if err != nil {
			return "", "", err
		}
		predecessor, err := registrationFromIndexedLog(ctx, chain.client, receipt, *prior, event.Registry)
		if err != nil {
			return "", "", err
		}
		for _, doc := range agreements {
			if predecessor.Agreement != (common.Address{}) && matchesRegistration(doc, predecessor) {
				return "withdrawal", fmt.Sprintf("Safe Harbor withdrawal `%s` still has a listed predecessor `%s`. Review the listing.", event.ID(), predecessor.Agreement), nil
			}
		}
	}
	if latest.TxHash == event.Log.TxHash && latest.Index == event.Log.Index {
		return "withdrawal", fmt.Sprintf("Safe Harbor withdrawal `%s` for adopter `%s`. Review the current listing.", event.ID(), event.Adopter), nil
	}
	return "historical", "", nil
}

func registryCursorID(registry config.Registry) string {
	return fmt.Sprintf("%d-%s", registry.Chain, registry.Address)
}

func indexedRegistrationLookup(cursors, index *firestore.CollectionRef) registrationLookup {
	return func(ctx context.Context, registry config.Registry, adopter common.Address, first, last, lastIndex uint64) (*ethtypes.Log, error) {
		if last < first {
			return nil, nil
		}
		cursor, err := cursors.Doc(registryCursorID(registry)).Get(ctx)
		if err != nil && status.Code(err) != codes.NotFound {
			return nil, err
		}
		next, _ := documentData(cursor)["nextBlock"].(int64)
		if next <= int64(last) {
			return nil, fmt.Errorf("receipt index for %s has not covered blocks through %d (nextBlock=%d)", registryCursorID(registry), last, next)
		}
		docs, err := index.Where("registryAdopter", "==", adopter.Hex()).Documents(ctx).GetAll()
		if err != nil {
			return nil, err
		}
		var latest *ethtypes.Log
		for _, doc := range docs {
			event := indexedEvent(doc.Data())
			log := event.Log
			if event.Registry.Chain != registry.Chain || event.Registry.Address != registry.Address ||
				log.BlockNumber < first || log.BlockNumber > last || log.BlockNumber == last && uint64(log.Index) > lastIndex {
				continue
			}
			if log.BlockHash == (common.Hash{}) || log.TxHash == (common.Hash{}) {
				return nil, fmt.Errorf("indexed registration %s lacks receipt provenance", doc.Ref.ID)
			}
			if latest == nil || log.BlockNumber > latest.BlockNumber || log.BlockNumber == latest.BlockNumber && log.Index > latest.Index {
				latest = &log
			}
		}
		return latest, nil
	}
}

func registrationHistoryLookup(cursors, index *firestore.CollectionRef, fallback registrationLookup, requireIndex bool) registrationLookup {
	indexed := indexedRegistrationLookup(cursors, index)
	return func(ctx context.Context, registry config.Registry, adopter common.Address, first, last, lastIndex uint64) (*ethtypes.Log, error) {
		snapshot, err := cursors.Doc(registryCursorID(registry)).Get(ctx)
		if err != nil && status.Code(err) != codes.NotFound {
			return nil, err
		}
		nextValue, _ := documentData(snapshot)["nextBlock"].(int64)
		if nextValue <= int64(first) {
			if requireIndex {
				return nil, fmt.Errorf("receipt index for %s has not covered block %d", registryCursorID(registry), first)
			}
			return fallback(ctx, registry, adopter, first, last, lastIndex)
		}
		next := uint64(nextValue)
		if next > last {
			return indexed(ctx, registry, adopter, first, last, lastIndex)
		}
		if last-next+1 > 10000 {
			return nil, fmt.Errorf("receipt index for %s is still catching up (nextBlock=%d, stableHead=%d)", registryCursorID(registry), next, last)
		}
		recent, err := fallback(ctx, registry, adopter, next, last, lastIndex)
		if recent != nil || err != nil {
			return recent, err
		}
		return indexed(ctx, registry, adopter, first, next-1, allLogIndices)
	}
}

func notifyCantina(docs []*firestore.DocumentSnapshot, dryRun bool) error {
	client, err := cantina.NewClient()
	if err != nil {
		return err
	}
	agreements, err := client.GetAgreements()
	if err != nil {
		return fmt.Errorf("Cantina discovery: %w", err)
	}
	published := make(map[string]bool, len(docs))
	for _, doc := range docs {
		published[doc.Ref.ID] = true
	}
	var failures error
	for _, agreement := range agreements {
		if !published[agreement.Slug] {
			failures = errors.Join(failures, sendDiscoveryAlert(fmt.Sprintf("🚨 *New Safe Harbor agreement on Cantina*\n\n`%s`\nRun `add_cantina_adoption.yml` to publish.", agreement.Slug), dryRun))
		}
	}
	return failures
}

func sendDiscoveryAlert(message string, dryRun bool) error {
	slog.Info("Unpublished Safe Harbor registry event or agreement", "message", message)
	if dryRun {
		return nil
	}
	return telegram.SendNotification(message, os.Getenv("TELEGRAM_BOT_TOKEN"), os.Getenv("TELEGRAM_CHAT_ID"))
}
