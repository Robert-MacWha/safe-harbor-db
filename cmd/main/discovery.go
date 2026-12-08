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
	"net/http"
	"os"
	"slices"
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

const discoveryDefaultBudget = 120

var errDiscoveryCatchUp = errors.New("registry catch-up deferred")

type discoveryResult struct {
	chain int
	err   error
}

type discoveryRun struct {
	deferred map[int]error
	failures error
}

func rpcBudgetOrUnavailable(err error) bool {
	var exhausted *rpcRetriesExhausted
	return errors.Is(err, errRPCRequestBudget) || errors.Is(err, errRPCDeadline) || errors.As(err, &exhausted)
}

func (r *discoveryRun) record(chain int, err error) {
	if err == nil {
		return
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, entry := range joined.Unwrap() {
			r.record(chain, entry)
		}
		return
	}
	if rpcBudgetOrUnavailable(err) || errors.Is(err, errDiscoveryCatchUp) {
		r.deferred[chain] = errors.Join(r.deferred[chain], err)
		return
	}
	r.failures = errors.Join(r.failures, err)
}

func (r *discoveryRun) warn(dryRun bool) {
	if len(r.deferred) == 0 {
		return
	}
	chains := make([]int, 0, len(r.deferred))
	for chain := range r.deferred {
		chains = append(chains, chain)
	}
	slices.Sort(chains)
	var labels, details []string
	for _, chain := range chains {
		labels = append(labels, fmt.Sprintf("eip155:%d", chain))
		details = append(details, fmt.Sprintf("eip155:%d: %s", chain, r.deferred[chain]))
	}
	message := fmt.Sprintf("Safe Harbor discovery deferred for %s. The next run will resume from saved progress.", strings.Join(labels, ", "))
	slog.Warn(message, "details", strings.Join(details, "; "))
	if !dryRun {
		if err := sendDiscoveryAlert(message, false); err != nil {
			slog.Warn("Could not deliver discovery warning", "error", err)
		}
	}
}

func runCheckNewAdoptions(cCtx *cli.Context) error {
	dryRun := cCtx.Bool("dry-run")
	cCtx.App.Metadata["dry-run"] = dryRun
	if !dryRun {
		_ = godotenv.Load()
	}
	ctx, cancel := context.WithTimeout(cCtx.Context, 75*time.Minute)
	defer cancel()

	var db *firestore.Client
	var err error
	protocolCol, agreementCol := getCollectionNames(cCtx)
	if !dryRun {
		db, err = firebase.NewFirestoreClient()
		if err != nil {
			return err
		}
		defer db.Close()
	}

	registries := make(map[int][]config.Registry)
	var chains []int
	for _, registry := range config.DiscoveryRegistries {
		if len(registries[registry.Chain]) == 0 {
			chains = append(chains, registry.Chain)
		}
		registries[registry.Chain] = append(registries[registry.Chain], registry)
	}
	transports := make(map[int]*rpcTransport, len(chains))
	for _, chain := range chains {
		transport, err := chainRPCTransport(chain)
		if err != nil {
			return err
		}
		budget, err := chainRPCSetting("RPC_REQUEST_BUDGET", chain, discoveryDefaultBudget)
		if err != nil {
			return err
		}
		if budget == 0 {
			return fmt.Errorf("RPC_REQUEST_BUDGET must be positive for chain %d", chain)
		}
		transport.budget = budget
		transports[chain] = transport
	}
	run := discoveryRun{deferred: make(map[int]error)}
	defer run.warn(dryRun)
	results := make(chan discoveryResult, len(chains))
	gate := make(chan struct{}, 3)
	for _, chain := range chains {
		go func() {
			select {
			case gate <- struct{}{}:
				defer func() { <-gate }()
			case <-ctx.Done():
				results <- discoveryResult{chain, ctx.Err()}
				return
			}
			results <- discoveryResult{chain, scanChain(ctx, db, agreementCol, chain, registries[chain], transports[chain])}
		}()
	}
	for range chains {
		result := <-results
		run.record(result.chain, result.err)
	}
	if dryRun {
		return run.failures
	}
	agreements := db.Collection(agreementCol)
	index := db.Collection(agreementCol + "_registrations")

	docs, err := agreements.Documents(ctx).GetAll()
	if err != nil {
		return errors.Join(run.failures, fmt.Errorf("read published agreements: %w", err))
	}
	listings, err := db.Collection(protocolCol).Documents(ctx).GetAll()
	if err != nil {
		return errors.Join(run.failures, err)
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
	err = notifyPending(ctx, db, index, published, transports, &run)
	return errors.Join(run.failures, err, notifyCantina(docs, false))
}

func scanChain(ctx context.Context, db *firestore.Client, agreementCol string, chain int, registries []config.Registry, transport *rpcTransport) error {
	started := time.Now()
	defer transport.report(started, "discovery")
	client, err := dialChain(ctx, chain, false, transport)
	if err != nil {
		return err
	}
	defer client.Close()
	head, err := stableBlock(ctx, client)
	if err != nil {
		return fmt.Errorf("chain %d: %w", chain, err)
	}
	width, err := chainRPCSetting("RPC_LOG_RANGE", chain, 5000)
	if err != nil {
		return err
	}
	if width == 0 {
		return fmt.Errorf("RPC_LOG_RANGE must be positive for chain %d", chain)
	}

	checkpointClient := client
	if endpoint := os.Getenv(fmt.Sprintf("RPC_CHECKPOINT_URL_%d", chain)); endpoint != "" {
		checkpointClient, err = dialRPC(ctx, chain, endpoint, transport)
		if err != nil {
			return err
		}
		defer checkpointClient.Close()
	}
	var failures error
	var dryEvents []registration
	for _, registry := range registries {
		scanCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
		failed := scanRegistry(scanCtx, db, agreementCol, client, checkpointClient, registry, head.Number.Uint64(), width, &dryEvents)
		cancel()
		if failed != nil {
			failures = errors.Join(failures, fmt.Errorf("eip155:%d registry v%d %s: %w", chain, registry.Version, registry.Address, failed))
			if rpcBudgetOrUnavailable(failed) {
				break
			}
		}
	}
	if db == nil && failures == nil {
		lookup := dryRegistrationLookup(dryEvents)
		for _, event := range dryEvents {
			state, alert, err := classifyNotification(ctx, discoveryChain{client, head}, event, firstRegistrationDate(event), nil, lookup)
			if err != nil {
				failures = errors.Join(failures, fmt.Errorf("%s: %w", event.ID(), err))
				if rpcBudgetOrUnavailable(err) {
					break
				}
				continue
			}
			slog.Info("Dry-run registration disposition", "id", event.ID(), "state", state, "alert", alert)
		}
	}
	return failures
}

func scanRegistry(ctx context.Context, db *firestore.Client, agreementCol string, client, checkpointClient *ethclient.Client, registry config.Registry, tip, width uint64, dryEvents *[]registration) error {
	checkpoint := checkpointFor(registry)
	if checkpoint.through == 0 {
		return fmt.Errorf("registry has no verified bootstrap checkpoint")
	}
	start, coveredFrom := checkpoint.through+1, checkpoint.completeFrom
	var cursor *firestore.DocumentRef
	var index, entities *firestore.CollectionRef
	bootstrap := true
	if db != nil {
		cursor = db.Collection(agreementCol + "_cursors").Doc(registryCursorID(registry))
		index = db.Collection(agreementCol + "_registrations")
		entities = db.Collection(agreementCol + "_adopters")
		snap, err := cursor.Get(ctx)
		if err == nil {
			next, _ := snap.Data()["nextBlock"].(int64)
			if next < int64(registry.FirstBlock) {
				return fmt.Errorf("invalid saved cursor %d", next)
			}
			start, coveredFrom, bootstrap = uint64(next), registry.FirstBlock, false
			if first, ok := snap.Data()["coveredFrom"].(int64); ok {
				if first < int64(registry.FirstBlock) || first > next {
					return fmt.Errorf("invalid saved coverage start %d", first)
				}
				coveredFrom = uint64(first)
			}
		} else if status.Code(err) != codes.NotFound {
			return err
		}
	}
	if start <= checkpoint.through {
		slog.Info("Skipping ledger checkpoint history", "registry", registryCursorID(registry), "savedNextBlock", start, "throughBlock", checkpoint.through)
		start, coveredFrom, bootstrap = checkpoint.through+1, checkpoint.completeFrom, true
	}
	if start > tip+1 {
		if bootstrap {
			slog.Info("Registry checkpoint is ahead of stable head", "chain", registry.Chain, "version", registry.Version, "registry", registry.Address, "from", start, "nextBlock", start, "stableHead", tip)
			return nil
		}
		return fmt.Errorf("%w: stable head %d is behind saved cursor %d", errDiscoveryCatchUp, tip, start)
	}
	persist := func(event registration) error {
		if db != nil {
			return indexRegistration(ctx, db, index, entities, event)
		}
		slog.Info("Validated registration", "id", event.ID(), "block", event.Log.BlockNumber)
		*dryEvents = append(*dryEvents, event)
		return nil
	}
	if bootstrap {
		if coveredFrom != registry.FirstBlock {
			slog.Warn("Historical registry gaps remain outside verified coverage", "registry", registryCursorID(registry), "coveredFrom", coveredFrom)
		}
		for _, known := range checkpoint.registrations {
			if !known.pending {
				continue
			}
			event, err := loadCheckpointRegistration(ctx, checkpointClient, registry, known)
			if err != nil {
				return err
			}
			if err := persist(event); err != nil {
				return err
			}
		}
		if cursor != nil {
			if err := saveRegistryCursor(ctx, db, cursor, start, coveredFrom); err != nil {
				return err
			}
		}
	}
	next := start
	defer func() {
		slog.Info("Registry scan", "chain", registry.Chain, "version", registry.Version, "registry", registry.Address, "from", start, "nextBlock", next, "stableHead", tip)
	}()

	for next <= tip {
		end := min(next+width-1, tip)
		callCtx, cancel := context.WithTimeout(ctx, 75*time.Second)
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
				slog.Info("Provider log range reduced", "chain", registry.Chain, "from", next, "to", end, "newWidth", width)
				continue
			}
			return rpcFailure(fmt.Sprintf("get logs %d–%d", next, end), err)
		}
		for _, log := range logs {
			if log.BlockNumber < next || log.BlockNumber > end {
				return fmt.Errorf("RPC returned an adoption outside requested blocks %d–%d", next, end)
			}
			callCtx, cancel := context.WithTimeout(ctx, 150*time.Second)
			receipt, err := validatedReceipt(callCtx, client, log.TxHash)
			var event registration
			if err == nil {
				event, err = validateRegistration(callCtx, client, receipt, log, registry)
			}
			cancel()
			if err != nil {
				return fmt.Errorf("validate %s/%d: %w", log.TxHash, log.Index, err)
			}
			if err := persist(event); err != nil {
				return fmt.Errorf("persist %s: %w", event.ID(), err)
			}
		}
		if cursor != nil {
			if err := saveRegistryCursor(ctx, db, cursor, end+1, coveredFrom); err != nil {
				return err
			}
		}
		next = end + 1
	}
	return nil
}

func saveRegistryCursor(ctx context.Context, db *firestore.Client, cursor *firestore.DocumentRef, next, coveredFrom uint64) error {
	return db.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		doc, err := tx.Get(cursor)
		if err != nil && status.Code(err) != codes.NotFound {
			return err
		}
		if previous, ok := documentData(doc)["nextBlock"].(int64); ok && previous >= int64(next) {
			return nil
		}
		return tx.Set(cursor, map[string]any{"nextBlock": int64(next), "coveredFrom": int64(coveredFrom)})
	})
}

func loadCheckpointRegistration(ctx context.Context, client *ethclient.Client, registry config.Registry, known checkpointRegistration) (registration, error) {
	receipt, err := validatedReceipt(ctx, client, known.log.TxHash)
	if err != nil {
		return registration{}, err
	}
	event, err := registrationFromIndexedLog(ctx, client, receipt, known.log, registry)
	if err != nil {
		return event, err
	}
	if event.Adopter != known.adopter {
		return event, fmt.Errorf("checkpoint adopter does not match receipt %s", known.log.TxHash)
	}
	return event, nil
}

func isRangeError(err error) bool {
	var httpErr rpc.HTTPError
	var rpcErr rpc.Error
	var message string
	switch {
	case errors.As(err, &httpErr):
		if httpErr.StatusCode != http.StatusBadRequest && httpErr.StatusCode != http.StatusRequestEntityTooLarge && httpErr.StatusCode != http.StatusUnprocessableEntity {
			return false
		}
		message = strings.ToLower(string(httpErr.Body))
	case errors.As(err, &rpcErr):
		message = strings.ToLower(err.Error())
	default:
		return false
	}
	var dataErr rpc.DataError
	if errors.As(err, &dataErr) {
		message += " " + strings.ToLower(fmt.Sprint(dataErr.ErrorData()))
	}
	for _, fragment := range []string{"rate limit", "too many requests", "throttl", "request limit", "quota", "timeout"} {
		if strings.Contains(message, fragment) {
			return false
		}
	}
	for _, fragment := range []string{"block range", "range limit", "ranges over", "blocks range", "too many results", "response size", "query returned more", "maximum number of blocks", "exceeds the maximum range", "limited to a", "query exceeds max block", "exceeds max block"} {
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

func notifyPending(ctx context.Context, db *firestore.Client, index *firestore.CollectionRef, agreements []map[string]any, transports map[int]*rpcTransport, run *discoveryRun) error {
	docs, err := index.Where("notificationState", "==", "pending").Documents(ctx).GetAll()
	if err != nil {
		return err
	}
	var failures error
	chains := make(map[int]discoveryChain)
	unavailable := make(map[int]bool)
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
		if unavailable[chain] || rpcBudgetOrUnavailable(run.deferred[chain]) {
			continue
		}
		connection, ok := chains[chain]
		if !ok {
			transport, ok := transports[chain]
			if !ok {
				return errors.Join(failures, fmt.Errorf("indexed registration %s has unsupported chain %d", doc.Ref.ID, chain))
			}
			client, err := dialChain(ctx, chain, false, transport)
			if err != nil {
				unavailable[chain] = true
				run.record(chain, err)
				continue
			}
			head, err := stableBlock(ctx, client)
			if err != nil {
				client.Close()
				unavailable[chain] = true
				run.record(chain, err)
				continue
			}
			connection = discoveryChain{client, head}
			chains[chain] = connection
		}
		lookup := registrationHistoryLookup(cursors, index, rpcRegistrationLookup(connection.client))
		state, alert, err := classifyNotification(ctx, connection, event, docDate(doc), agreements, lookup)
		if err != nil {
			run.record(chain, fmt.Errorf("%s: %w", doc.Ref.ID, err))
			continue
		}
		if alert != "" {
			if err := sendDiscoveryAlert(alert, false); err != nil {
				failures = errors.Join(failures, err)
				continue
			}
		}
		err = db.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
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

var errHistoricalCoverageGap = errors.New("registry history has ledger gaps")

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
	if errors.Is(err, errHistoricalCoverageGap) && event.Registry.Version == 3 {
		for _, doc := range agreements {
			if matchesRegistration(doc, event) {
				return "published", "", nil
			}
		}
		return "needs_registry_review", fmt.Sprintf("Safe Harbor registration `%s` matches the current registry pointer but crosses a documented historical gap. Review the event before publishing.", event.ID()), nil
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

func indexedAdoptionLog(ctx context.Context, index *firestore.CollectionRef, registry config.Registry, adopter common.Address, first, last, lastIndex uint64) (*ethtypes.Log, error) {
	latest := checkpointFor(registry).latest(adopter, first, last, lastIndex)
	if index == nil || last < first {
		return latest, nil
	}
	docs, err := index.Where("registryAdopter", "==", adopter.Hex()).Documents(ctx).GetAll()
	if err != nil {
		return nil, err
	}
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
		latest = laterLog(&log, latest)
	}
	return latest, nil
}

func registrationHistoryLookup(cursors, index *firestore.CollectionRef, fallback registrationLookup) registrationLookup {
	return func(ctx context.Context, registry config.Registry, adopter common.Address, first, last, lastIndex uint64) (*ethtypes.Log, error) {
		if last < first {
			return nil, nil
		}
		snapshot, err := cursors.Doc(registryCursorID(registry)).Get(ctx)
		if err != nil && status.Code(err) != codes.NotFound {
			return nil, err
		}
		data := documentData(snapshot)
		nextValue, _ := data["nextBlock"].(int64)
		if nextValue <= 0 {
			return nil, fmt.Errorf("%w: receipt index for %s has no saved cursor", errDiscoveryCatchUp, registryCursorID(registry))
		}
		coveredFrom, _ := data["coveredFrom"].(int64)
		next := uint64(nextValue)
		if checkpoint := checkpointFor(registry); next <= checkpoint.through {
			next, coveredFrom = checkpoint.through+1, int64(checkpoint.completeFrom)
		}
		if next <= last {
			if last-next+1 > 10000 {
				return nil, fmt.Errorf("%w: receipt index for %s (nextBlock=%d, stableHead=%d)", errDiscoveryCatchUp, registryCursorID(registry), next, last)
			}
			recent, err := fallback(ctx, registry, adopter, max(first, next), last, lastIndex)
			if recent != nil || err != nil {
				return recent, err
			}
		}
		indexedLast := min(last, next-1)
		if indexedLast < first {
			return nil, nil
		}
		if indexedLast < last {
			lastIndex = allLogIndices
		}
		latest, err := indexedAdoptionLog(ctx, index, registry, adopter, first, indexedLast, lastIndex)
		if err != nil {
			return nil, err
		}
		return checkedHistoryCoverage(registry, first, uint64(coveredFrom), latest)
	}
}

func dryRegistrationLookup(events []registration) registrationLookup {
	return func(_ context.Context, registry config.Registry, adopter common.Address, first, last, lastIndex uint64) (*ethtypes.Log, error) {
		checkpoint := checkpointFor(registry)
		latest := checkpoint.latest(adopter, first, last, lastIndex)
		for _, event := range events {
			log := event.Log
			if event.Registry == registry && event.Adopter == adopter &&
				log.BlockNumber >= first && log.BlockNumber <= last &&
				(log.BlockNumber < last || uint64(log.Index) <= lastIndex) {
				latest = laterLog(&log, latest)
			}
		}
		return checkedHistoryCoverage(registry, first, checkpoint.completeFrom, latest)
	}
}

func checkedHistoryCoverage(registry config.Registry, first, coveredFrom uint64, latest *ethtypes.Log) (*ethtypes.Log, error) {
	if first < coveredFrom && (latest == nil || latest.BlockNumber < coveredFrom) {
		return nil, fmt.Errorf("%w: %s before block %d", errHistoricalCoverageGap, registryCursorID(registry), coveredFrom)
	}
	return latest, nil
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
