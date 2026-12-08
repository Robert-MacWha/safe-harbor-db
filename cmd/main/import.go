package main

import (
	"SHDB/pkg/config"
	"SHDB/pkg/contracts/adoptiondetails"
	adoptv2 "SHDB/pkg/contracts/adoptiondetailsv2"
	"SHDB/pkg/defiliama"
	"SHDB/pkg/firebase"
	"SHDB/pkg/telegram"
	"SHDB/pkg/types"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/url"
	"os"
	"reflect"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/joho/godotenv"
	"github.com/urfave/cli/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func onchainImportCommand(name string, version int) *cli.Command {
	return &cli.Command{
		Name:  name,
		Usage: fmt.Sprintf("Import a registration from a v%d registry", version),
		Action: func(cCtx *cli.Context) error {
			return runOnchainImport(cCtx, version)
		},
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "slug", Usage: "DeFiLlama protocol slug", Required: true},
			&cli.IntFlag{Name: "chain", Usage: "EVM registration chain ID", Required: true},
			&cli.StringFlag{Name: "txhash", Usage: "Registration transaction hash", Required: true},
			&cli.UintFlag{Name: "log-index", Usage: "Transaction receipt log index (required for multiple adoptions)"},
			&cli.StringFlag{Name: "adoptionProposalUri", Usage: "Adoption proposal URI"},
			&cli.StringFlag{Name: "bugBounty", Usage: "Bug bounty program URL"},
			&cli.StringFlag{Name: "approve-terms", Usage: "SHA-256 of the reviewed terms change shown by the importer"},
			&cli.BoolFlag{Name: "force", Usage: "Update an existing protocol listing"},
			&cli.BoolFlag{Name: "prod", Usage: "Target the production collections"},
			&cli.BoolFlag{Name: "registration-only", Usage: "Print the validated historical event in a dry run without planning a listing write"},
			&cli.BoolFlag{Name: "dry-run", Usage: "Print a new-listing template without connecting to Firestore or Telegram"},
		},
	}
}

type documentReference string

type documentChange struct {
	Document  string         `json:"document"`
	Operation string         `json:"operation"`
	Fields    map[string]any `json:"fields"`
}

func printDocumentChanges(out io.Writer, changes any) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(changes)
}

func runOnchainImport(cCtx *cli.Context, version int) error {
	dryRun := cCtx.Bool("dry-run")
	registrationOnly := cCtx.Bool("registration-only")
	cCtx.App.Metadata["dry-run"] = dryRun
	if !dryRun {
		_ = godotenv.Load()
	}
	ctx, cancel := context.WithTimeout(cCtx.Context, 5*time.Minute)
	defer cancel()

	slug, chain := cCtx.String("slug"), cCtx.Int("chain")
	if slug == "" || slug == "." || slug == ".." || strings.Contains(slug, "/") {
		return fmt.Errorf("invalid protocol slug %q", slug)
	}
	var hash common.Hash
	if err := hash.UnmarshalText([]byte(cCtx.String("txhash"))); err != nil {
		return fmt.Errorf("invalid transaction hash: %w", err)
	}
	allowed := false
	for _, registry := range config.ImportRegistries {
		if registry.Chain == chain && registry.Version == version && (!cCtx.Bool("prod") || registry.Production()) {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("chain %d and registry family %d are not enabled for the selected collections", chain, version)
	}
	if registrationOnly && !dryRun {
		return fmt.Errorf("--registration-only requires --dry-run")
	}
	if cCtx.IsSet("approve-terms") && (dryRun || !cCtx.Bool("force")) {
		return fmt.Errorf("--approve-terms requires a live --force import")
	}
	if dryRun && cCtx.Bool("force") {
		return fmt.Errorf("dry run previews a new listing only; --force requires live Firestore listing and agreement state")
	}

	started := time.Now()
	transport, err := chainRPCTransport(chain)
	if err != nil {
		return err
	}
	defer transport.report(started, "import "+slug)
	client, err := dialChain(ctx, chain, dryRun, transport)
	if err != nil {
		return err
	}
	defer client.Close()
	var logIndex *uint
	if cCtx.IsSet("log-index") {
		index := cCtx.Uint("log-index")
		logIndex = &index
	}
	event, err := registrationByTransaction(ctx, client, chain, version, hash, logIndex)
	if err != nil {
		return err
	}
	head, err := stableBlock(ctx, client)
	if err != nil {
		return err
	}
	if event.Log.BlockNumber > head.Number.Uint64() {
		return fmt.Errorf("registration block %d is above stable head %d", event.Log.BlockNumber, head.Number)
	}
	if registrationOnly {
		fields := event.fields()
		if first := firstRegistrationDate(event); !first.IsZero() {
			fields["original_adoption_date"] = first
		}
		return printDocumentChanges(cCtx.App.Writer, fields)
	}
	if event.Agreement == (common.Address{}) {
		return fmt.Errorf("registration %s withdraws an agreement", event.ID())
	}
	protocolCol, agreementCol := getCollectionNames(cCtx)
	var index *firestore.CollectionRef
	var db *firestore.Client
	if !dryRun {
		db, err = firebase.NewFirestoreClient()
		if err != nil {
			return err
		}
		defer db.Close()
		index = db.Collection(agreementCol + "_registrations")
	}
	if err := requireCurrentRegistration(ctx, client, head, event, importHistoryLookup(index, event)); err != nil {
		return err
	}
	details, schema, name, err := agreementDetails(ctx, client, event, head.Number, !dryRun)
	if err != nil {
		return err
	}

	protocolPath := protocolCol + "/" + slug
	eventPath := agreementCol + "/" + event.ID()

	protocol, err := defiliama.GetMetadata(slug)
	if err != nil {
		slog.Warn("DeFiLlama metadata unavailable", "slug", slug, "error", err)
		protocol = types.Protocol{Slug: slug, Name: name}
	}
	protocolFields := map[string]any{
		"name": protocol.Name, "slug": slug, "website": protocol.Website, "icon": protocol.Icon,
		"category": protocol.Category, "contactDetails": "", "adoptionEntity": event.entityKey(), "safeHarborAgreement": documentReference(eventPath),
	}
	var tvlErr error
	newListing := true
	if db != nil {
		_, err := db.Doc(protocolPath).Get(ctx)
		if err != nil && status.Code(err) != codes.NotFound {
			return err
		}
		newListing = status.Code(err) == codes.NotFound
	}
	_, knownMigration := migrationOrigin(event)
	if newListing && !(dryRun && knownMigration) {
		var value float64
		value, tvlErr = defiliama.GetTvl(slug)
		if tvlErr == nil {
			protocolFields["tvl"] = value
			protocolFields["tvl_updated_at"] = time.Now().UTC()
			protocolFields["tvl_observed_source_slug"] = slug
			protocolFields["tvl_status"] = "observed"
			if parent := tvlIncludedIn(slug); parent != "" {
				protocolFields["tvl_included_in"] = parent
			}
		}
		if dryRun && tvlErr != nil {
			return fmt.Errorf("new listing requires a DeFiLlama TVL observation: %w", tvlErr)
		}
	}

	if bounty := cCtx.String("bugBounty"); bounty != "" {
		protocolFields["bugBounty"] = bounty
	}

	agreementFields := event.fields()
	agreementFields["protocol"] = documentReference(protocolPath)
	agreementFields["slug"] = "onchain-" + event.ID()
	agreementFields["version"] = schema
	agreementFields["agreementDetails"] = firestoreShape(reflect.ValueOf(details))
	agreementFields["termsObservedBlock"] = head.Number.Int64()
	agreementFields["termsObservedBlockHash"] = head.Hash().Hex()
	if schema == types.SealV1 {
		scopeBlock := event.Log.BlockNumber
		if event.Registry.Version > 1 {
			scopeBlock = legacyScopeBlocks[event.adopterKey()+"-"+strings.ToLower(event.Agreement.Hex())]
			if scopeBlock == 0 {
				return fmt.Errorf("cannot verify the V1 scope activation block for %s", event.ID())
			}
		}
		agreementFields["scopeActivationBlock"] = int64(scopeBlock)
		agreementFields["createdBlock"] = int64(scopeBlock)
	}
	var tx struct {
		From      common.Address
		Hash      common.Hash
		BlockHash common.Hash
	}
	if err := client.Client().CallContext(ctx, &tx, "eth_getTransactionByHash", hash); err != nil {
		return rpcFailure("read registration transaction sender", err)
	}
	if tx.Hash != hash || tx.BlockHash != event.Log.BlockHash || tx.From == (common.Address{}) {
		return fmt.Errorf("registration transaction does not match its receipt")
	}
	agreementFields["creator"] = tx.From.Hex()
	agreementFields["adoptionProposalURI"] = cCtx.String("adoptionProposalUri")

	confirmed, err := client.HeaderByNumber(ctx, head.Number)
	if err != nil {
		return rpcFailure("recheck terms observation block", err)
	}
	if confirmed.Hash() != head.Hash() {
		return fmt.Errorf("terms observation block changed during import")
	}

	if dryRun {
		first := firstRegistrationDate(event)
		if first.IsZero() {
			return fmt.Errorf("migration requires a verified earlier original adoption date")
		}
		protocolFields["original_adoption_date"] = first
		agreementFields["original_adoption_date"] = first
		queueFields := publicationFields(event, first)

		if predecessor, ok := migrationOrigin(event); ok {
			return printDocumentChanges(cCtx.App.Writer, map[string]any{
				"operation":         "reuse_matching_agreement",
				"legacyRegistry":    predecessor.Registry,
				"legacyTransaction": predecessor.Transaction,
				"legacyLogIndex":    predecessor.LogIndex,
				"registration":      queueFields,
			})
		}
		return printDocumentChanges(cCtx.App.Writer, []documentChange{
			{Document: protocolPath, Operation: "create_if_absent", Fields: protocolFields},
			{Document: eventPath, Operation: "create_or_merge", Fields: agreementFields},
			{Document: adopterPath(agreementCol, event), Operation: "merge_earliest_date", Fields: map[string]any{"original_adoption_date": first}},
			{Document: agreementCol + "_registrations/" + event.ID(), Operation: "create_or_merge", Fields: queueFields},
		})
	}

	if err := publishRegistration(ctx, db, event, agreementCol, protocolPath, eventPath, protocolFields, agreementFields, cCtx.Bool("force"), cCtx.String("approve-terms"), tvlErr); err != nil {
		return err
	}
	slog.Info("Published Safe Harbor agreement", "slug", slug, "registration", event.ID())
	message := fmt.Sprintf("🚨 New Safe Harbor Adoption\n\nProtocol: %s\nURL: https://safeharbor.securityalliance.org/database/%s", slug, url.PathEscape(slug))
	if err := telegram.SendNotification(message, os.Getenv("TELEGRAM_BOT_TOKEN"), os.Getenv("TELEGRAM_CHAT_ID")); err != nil {
		slog.Warn("Could not send import notification", "error", err)
	}
	return nil
}

func registrationByTransaction(ctx context.Context, client *ethclient.Client, chain, version int, hash common.Hash, index *uint) (registration, error) {
	receipt, err := validatedReceipt(ctx, client, hash)
	if err != nil {
		return registration{}, fmt.Errorf("read registration receipt: %w", err)
	}
	var found registration
	for _, log := range receipt.Logs {
		if log == nil || len(log.Topics) == 0 || log.Topics[0] != adoptionTopics[version] || (index != nil && log.Index != *index) {
			continue
		}
		for _, registry := range config.ImportRegistries {
			if registry.Chain != chain || registry.Version != version || log.Address != registry.Contract() || log.BlockNumber < registry.FirstBlock {
				continue
			}
			if found.Timestamp.IsZero() {
				found, err = validateRegistration(ctx, client, receipt, *log, registry)
				if err != nil {
					return registration{}, err
				}
			} else {
				return registration{}, fmt.Errorf("multiple registry v%d logs in %s; select one with --log-index", version, hash)
			}
		}
	}
	if found.Timestamp.IsZero() {
		return registration{}, fmt.Errorf("no matching registry v%d adoption in receipt %s on chain %d", version, hash, chain)
	}
	return found, nil
}

func agreementDetails(ctx context.Context, client *ethclient.Client, event registration, block *big.Int, nameEVMAccounts bool) (any, types.SafeHarborVersion, string, error) {
	opts := &bind.CallOpts{Context: ctx, BlockNumber: block}
	var modernErr error
	if event.Registry.Version >= 2 {
		contract, err := adoptv2.NewAdoptiondetails(event.Agreement, client)
		if err != nil {
			return nil, "", "", err
		}
		raw, err := contract.GetDetails(opts)
		if err == nil {
			if err := validateBountyNumbers(raw.BountyTerms.BountyPercentage, raw.BountyTerms.BountyCapUSD, raw.BountyTerms.AggregateBountyCapUSD); err != nil {
				return nil, "", "", err
			}
			if int(raw.BountyTerms.Identity) >= len(types.Identities) {
				return nil, "", "", fmt.Errorf("invalid bounty identity")
			}
			for _, chain := range raw.Chains {
				for _, account := range chain.Accounts {
					if account.ChildContractScope > 3 {
						return nil, "", "", fmt.Errorf("invalid scope on chain %s", chain.Caip2ChainId)
					}
				}
			}
			var details types.AgreementDetailsV2
			details.FromRawAgreementDetails(raw)
			if nameEVMAccounts && os.Getenv("SCAN_KEY") != "" {
				details.TryNameAddressesByCAIP2(getScanClient)
			}
			return details, types.SealV2, details.Name, nil
		}
		modernErr = err
	}
	if event.Registry.Version >= 2 && !event.Migration {
		return nil, "", "", rpcFailure("read agreement terms", modernErr)
	}
	contract, err := adoptiondetails.NewAdoptiondetails(event.Agreement, client)
	if err != nil {
		return nil, "", "", err
	}
	raw, err := contract.GetDetails(opts)
	if err != nil {
		return nil, "", "", rpcFailure("read legacy agreement terms", err)
	}
	if err := validateBountyNumbers(raw.BountyTerms.BountyPercentage, raw.BountyTerms.BountyCapUSD); err != nil {
		return nil, "", "", err
	}
	var details types.AgreementDetailsV1
	if err := details.FromRawAgreementDetails(&raw); err != nil {
		return nil, "", "", err
	}
	if nameEVMAccounts && os.Getenv("SCAN_KEY") != "" {
		if scan, err := getScanClient(event.Registry.Chain); err == nil {
			details.TryNameAddresses(scan)
		}
	}
	return details, types.SealV1, details.Name, nil
}

func resolveReferences(db *firestore.Client, fields map[string]any) map[string]any {
	resolved := make(map[string]any, len(fields))
	for key, value := range fields {
		if path, ok := value.(documentReference); ok {
			value = db.Doc(string(path))
		}
		resolved[key] = value
	}
	return resolved
}

func adopterPath(agreementCol string, event registration) string {
	return agreementCol + "_adopters/" + event.entityKey()
}

func documentData(doc *firestore.DocumentSnapshot) map[string]any {
	if doc == nil || !doc.Exists() {
		return nil
	}
	return doc.Data()
}

func docDate(doc *firestore.DocumentSnapshot) time.Time {
	date, _ := documentData(doc)["original_adoption_date"].(time.Time)
	return date
}

func earliestDate(candidates ...time.Time) time.Time {
	var first time.Time
	for _, date := range candidates {
		if !date.IsZero() && (first.IsZero() || date.Before(first)) {
			first = date
		}
	}
	return first
}

func firstRegistrationDate(event registration, earlier ...time.Time) time.Time {
	known, _ := time.Parse(time.DateOnly, originalDatesByEntity[event.entityKey()])
	earlier = append(earlier, known)
	if !event.Migration && event.Agreement != (common.Address{}) {
		earlier = append(earlier, event.Timestamp.UTC().Truncate(24*time.Hour))
	}
	return earliestDate(earlier...)
}

func validateBountyNumbers(values ...*big.Int) error {
	fields := []string{"bountyPercentage", "bountyCapUSD", "aggregateBountyCapUSD"}
	for index, value := range values {
		if value == nil || value.Sign() < 0 || value.BitLen() > 53 {
			return fmt.Errorf("%s exceeds the exact integer range of the directory", fields[index])
		}
	}
	return nil
}

func firestoreShape(value reflect.Value) any {
	switch value.Kind() {
	case reflect.Struct:
		fields := make(map[string]any)
		for i := 0; i < value.NumField(); i++ {
			if name := value.Type().Field(i).Tag.Get("firestore"); name != "" {
				fields[name] = firestoreShape(value.Field(i))
			}
		}
		return fields
	case reflect.Slice:
		entries := make([]any, value.Len())
		for i := range entries {
			entries[i] = firestoreShape(value.Index(i))
		}
		return entries
	default:
		return value.Interface()
	}
}

func publicationFields(event registration, first time.Time) map[string]any {
	fields := event.fields()
	fields["notificationState"] = "published"
	fields["originalDateUnresolved"] = false
	fields["original_adoption_date"] = first
	return fields
}

func importHistoryLookup(index *firestore.CollectionRef, selected registration) registrationLookup {
	return func(ctx context.Context, registry config.Registry, adopter common.Address, first, last, lastIndex uint64) (*ethtypes.Log, error) {
		latest, err := indexedAdoptionLog(ctx, index, registry, adopter, first, last, lastIndex)
		if err != nil {
			return nil, err
		}
		if registry == selected.Registry && adopter == selected.Adopter &&
			selected.Log.BlockNumber >= first && selected.Log.BlockNumber <= last &&
			(selected.Log.BlockNumber < last || uint64(selected.Log.Index) <= lastIndex) {
			return laterLog(&selected.Log, latest), nil
		}
		return latest, nil
	}
}
