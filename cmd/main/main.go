package main

import (
	"SHDB/pkg/cantina"
	"SHDB/pkg/defiliama"
	"SHDB/pkg/firebase"
	"SHDB/pkg/scan"
	"SHDB/pkg/telegram"
	"SHDB/pkg/types"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/joho/godotenv"
	"github.com/lmittmann/tint"
	"github.com/urfave/cli/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	ProtocolCollectionName  = "protocols"
	AgreementCollectionName = "safeHarborAgreements"
)

func main() {
	app := &cli.App{
		Name:     "shdb",
		Usage:    "SHDB is a cli manager for Skylock's firestore safe harbor database",
		Metadata: make(map[string]any),
		Commands: []*cli.Command{
			onchainImportCommand("add-adoption", 1),
			onchainImportCommand("add-adoption-v2", 2),
			onchainImportCommand("add-adoption-v3", 3),
			originalDatesCommand(),
			{
				Name:   "add-cantina-adoption",
				Usage:  "Adds an adoption from Cantina to the database",
				Action: runAddCantinaAdoption,
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "cantina-id",
						Usage:    "Cantina ID of the adopting protocol",
						Required: true,
					},
					&cli.StringFlag{
						Name:     "defiliama-slug",
						Usage:    "Defiliama slug of the adopting protocol",
						Required: true,
					},
					&cli.BoolFlag{
						Name:  "force",
						Usage: "Force the command to run even if the protocol already exists in the database",
						Value: false,
					},
					&cli.BoolFlag{
						Name:  "prod",
						Usage: "Run in production mode. If false, writes to a test collection",
						Value: false,
					},
				},
			},
			{
				Name:   "refresh-tvl",
				Usage:  "Refresh the TVL of a protocol in the database",
				Action: runRefreshTvl,
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "slug",
						Usage:    "Defiliama slug of the protocol. If 'all', refreshes all protocols",
						Required: true,
					},
					&cli.BoolFlag{
						Name:  "prod",
						Usage: "Run in production mode. If false, writes to a test collection",
						Value: false,
					},
				},
			},
			{
				Name:   "refresh-child-contracts",
				Usage:  "Refresh the child contracts of all agreements in the database",
				Action: runRefreshChildContracts,
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "dry-run", Usage: "Validate child discovery without writing"},
					&cli.BoolFlag{
						Name:  "prod",
						Usage: "Run in production mode. If false, writes to a test collection",
						Value: false,
					},
				},
			},
			{
				Name:   "refresh-adoption-dates",
				Usage:  "Refreshes the adoption dates of all agreements in the database",
				Action: runRefreshAdoptionDates,
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:  "prod",
						Usage: "Run in production mode. If false, writes to a test collection",
						Value: false,
					},
				},
			},
			{
				Name:   "check-new-adoptions",
				Usage:  "Checks for new adoptions and sends notifications",
				Action: runCheckNewAdoptions,
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:  "prod",
						Usage: "Run in production mode. If false, reads from a test collection",
						Value: false,
					},
					&cli.BoolFlag{
						Name:  "dry-run",
						Usage: "Scan from evidence checkpoints without Firestore credentials or notifications",
						Value: false,
					},
				},
			},
		},
	}

	slog.SetDefault(slog.New(tint.NewHandler(os.Stderr, &tint.Options{
		AddSource: true,
		Level:     slog.LevelDebug,
	})))

	err := app.Run(os.Args)
	if err != nil {
		if os.Getenv("DEV") != "1" && app.Metadata["dry-run"] != true {
			telegram.SendNotification(
				"Error running SHDB. Review the GitHub Actions log.",
				os.Getenv("TELEGRAM_BOT_TOKEN"),
				os.Getenv("TELEGRAM_CHAT_ID"),
			)
		}

		slog.Error("app.Run", "error", err)
		os.Exit(1)
	}
}

func runAddCantinaAdoption(cCtx *cli.Context) error {
	_ = godotenv.Load()

	//* Load config
	cantinaID := cCtx.String("cantina-id")
	defiliamaSlug := cCtx.String("defiliama-slug")
	force := cCtx.Bool("force")

	protocolCol, agreementCol := getCollectionNames(cCtx)

	fClient, err := firebase.NewFirestoreClient()
	if err != nil {
		return fmt.Errorf("NewFirestoreClient: %w", err)
	}

	cClient, err := cantina.NewClient()
	if err != nil {
		return fmt.Errorf("NewClient: %w", err)
	}

	err = addCantinaAdoption(cClient, fClient, protocolCol, agreementCol, cantinaID, defiliamaSlug, force)
	if err != nil {
		return fmt.Errorf("addCantinaAdoption: %w", err)
	}

	return nil
}

func runRefreshChildContracts(cCtx *cli.Context) error {
	_ = godotenv.Load()
	protocolCol, agreementCol := getCollectionNames(cCtx)
	fClient, err := firebase.NewFirestoreClient()
	if err != nil {
		return fmt.Errorf("NewFirestoreClient: %w", err)
	}
	defer fClient.Close()

	ctx, cancel := context.WithTimeout(cCtx.Context, 30*time.Minute)
	defer cancel()
	documents, err := fClient.Collection(agreementCol).Documents(ctx).GetAll()
	if err != nil {
		return err
	}
	// A protocol points at its current agreement. Previous versions remain
	// in the collection as historical records and must not acquire new children.
	protocols, err := fClient.Collection(protocolCol).Documents(ctx).GetAll()
	if err != nil {
		return err
	}
	refs := map[string]string{}
	for _, p := range protocols {
		// The field is optional for protocols with no published adoption.
		value := p.Data()["safeHarborAgreement"]
		if value == nil {
			continue
		}
		r, _ := value.(*firestore.DocumentRef)
		if r == nil {
			return fmt.Errorf("invalid agreement reference for protocol %s", p.Ref.ID)
		}
		refs[p.Ref.ID] = r.Path
	}
	versions := map[string]string{}
	for _, d := range documents {
		versions[d.Ref.Path] = fieldString(d.Data(), "version")
	}
	active, err := activeV1Agreements(refs, versions)
	if err != nil {
		return err
	}
	slog.Info("Selected current Ethereum refresh candidates", "protocols", len(protocols), "unlinked", len(protocols)-len(refs), "allAgreements", len(documents), "currentV1", len(active))
	key := os.Getenv("SCAN_KEY")
	if key == "" {
		return errors.New("SCAN_KEY required for Etherscan V2")
	}
	client := scan.NewRateLimitedClient(key, 1)
	eth, err := getChainClient(1)
	if err != nil {
		return err
	}
	defer eth.Close()
	id, err := eth.ChainID(ctx)
	if err != nil || id.Cmp(big.NewInt(1)) != 0 {
		return errors.New("cannot verify Ethereum RPC chain ID")
	}
	head, err := eth.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err != nil {
		return errors.New("cannot read finalized Ethereum block")
	}
	dry := cCtx.Bool("dry-run")
	slog.Info("Refreshing Ethereum child contracts", "dryRun", dry, "block", head.Number)
	var failures error
	for _, doc := range documents {
		if err := ctx.Err(); err != nil {
			return errors.Join(failures, err)
		}
		if !active[doc.Ref.Path] {
			continue
		}
		if err := refreshChildContractSealV1(ctx, doc, client, eth, head.Number, dry); err != nil {
			failures = errors.Join(failures, fmt.Errorf("%s: %w", doc.Ref.ID, err))
		}
	}
	return failures
}

func activeV1Agreements(refs, versions map[string]string) (map[string]bool, error) {
	active := map[string]bool{}
	for protocol, path := range refs {
		if path == "" || versions[path] == "" {
			return nil, fmt.Errorf("unresolved agreement for protocol %s", protocol)
		}
		if versions[path] == string(types.SealV1) {
			active[path] = true
		}
	}
	if len(active) == 0 {
		return nil, errors.New("no current V1 agreements found; verify Firestore collections")
	}
	return active, nil
}
func runRefreshAdoptionDates(cCtx *cli.Context) error {
	_ = godotenv.Load()

	_, agreementCol := getCollectionNames(cCtx)

	fClient, err := firebase.NewFirestoreClient()
	if err != nil {
		return fmt.Errorf("NewFirestoreClient: %w", err)
	}

	agreements := fClient.Collection(agreementCol)
	documents, err := agreements.Documents(context.Background()).GetAll()
	if err != nil {
		return fmt.Errorf("firestore.GetAll: %w", err)
	}

	for _, doc := range documents {
		slug := doc.Ref.ID
		slog.Info("Refreshing adoption date for agreement", "slug", slug)
		err = refreshAdoptionDate(fClient, agreementCol, slug)
		if err != nil {
			slog.Warn("refreshChildContracts", "error", err)
		}
	}

	return nil
}

func addCantinaAdoption(
	cClient *cantina.Client,
	fClient *firestore.Client,
	protocolCol string,
	agreementCol string,
	cantinaID string,
	defiliamaSlug string,
	force bool,
) error {
	protocol, err := defiliama.GetProtocol(defiliamaSlug)
	if err != nil {
		slog.Error("defiliama.GetProtocol", "slug", defiliamaSlug, "error", err)
		slog.Info("Falling back to no Defiliama protocol data")

		protocol = types.Protocol{
			Slug: defiliamaSlug,
			Name: defiliamaSlug,
		}
	}

	// Fetch safe harbor agreement from Cantina
	agreement, err := cClient.GetAgreement(cantinaID)
	if err != nil {
		return fmt.Errorf("GetAgreement: %w", err)
	}

	//* Upload protocol & adoption to firestore if not already present
	protocolDocRef, err := uploadProtocol(fClient, protocol, protocolCol, force)
	if err != nil {
		return fmt.Errorf("uploadProtocol: %w", err)
	}
	agreement.Protocol = protocolDocRef

	// Upload safe harbor adoption
	slug := "cantina-" + cantinaID
	slog.Info("Uploading adoption", "adoption", slug)
	agreementDocRef := fClient.Collection(agreementCol).Doc(slug)
	_, err = agreementDocRef.Set(context.Background(), agreement)
	if err != nil {
		return fmt.Errorf("firestore.Set: %w", err)
	}

	// Update protocol with safe harbor agreement reference
	slog.Info("Updating protocol with safe harbor agreement reference")
	protocol.SafeHarborAgreement = agreementDocRef
	_, err = protocolDocRef.Set(context.Background(), protocol)
	if err != nil {
		return fmt.Errorf("firestore.Set: %w", err)
	}

	slog.Info("Successfully added adoption to database")
	// Send Telegram notification
	telegramMessage := "🚨 New Cantina Safe Harbor Adoption\n\n"
	telegramMessage += fmt.Sprintf("Protocol: %s\n", slug)
	telegramMessage += fmt.Sprintf("URL: https://safe-harbor-d9e89.web.app/%s\n", slug)

	err = telegram.SendNotification(telegramMessage, os.Getenv("TELEGRAM_BOT_TOKEN"), os.Getenv("TELEGRAM_CHAT_ID"))
	if err != nil {
		slog.Error("Failed to send Telegram notification", "error", err)
	}
	return nil
}

func refreshAdoptionDate(
	fClient *firestore.Client,
	agreementCol string,
	slug string,
) error {
	doc, err := fClient.Collection(agreementCol).Doc(slug).Get(context.Background())
	if err != nil {
		return fmt.Errorf("firestore.Get: %w", err)
	}

	if _, managed := doc.Data()["registrationTimestamp"]; managed {
		return nil
	}

	var version types.AgreementVersion
	if err := doc.DataTo(&version); err != nil {
		return fmt.Errorf("firestore.DataTo(version): %w", err)
	}

	switch version.Version {
	case types.SealV1:
		var agreement types.SafeHarborAgreementV1
		if err := doc.DataTo(&agreement); err != nil {
			return fmt.Errorf("firestore.DataTo(seal v1): %w", err)
		}

		eClient, err := getChainClient(agreement.RegistryChainID)
		if err != nil {
			return fmt.Errorf("getChainClient: %w", err)
		}

		tx := agreement.RegistryTransaction
		txHash := common.HexToHash(tx)
		txBody, err := eClient.TransactionReceipt(context.Background(), txHash)
		if err != nil {
			return fmt.Errorf("rpc.TransactionByHash: %w", err)
		}

		agreement.CreatedBlock = int(txBody.BlockNumber.Int64())

		block, err := eClient.BlockByNumber(context.Background(), txBody.BlockNumber)
		if err != nil {
			return fmt.Errorf("rpc.BlockByNumber: %w", err)
		}

		agreement.CreatedAt = time.UnixMilli(int64(block.Time() * 1000))

		_, err = doc.Ref.Update(context.Background(), []firestore.Update{
			{Path: "createdAt", Value: agreement.CreatedAt},
			{Path: "createdBlock", Value: agreement.CreatedBlock},
		}, firestore.LastUpdateTime(doc.UpdateTime))
		if err != nil {
			return fmt.Errorf("firestore.Set: %w", err)
		}
	case types.ImmunefiV1:
		return nil
	default:
		slog.Error("refreshAdoptionDate not implemented", "version", version.Version, "slug", slug)
		return nil
	}

	return nil
}

func refreshChildContractSealV1(ctx context.Context, doc *firestore.DocumentSnapshot, client *scan.RateLimitedClient, eth *ethclient.Client, head *big.Int, dry bool) error {
	data := doc.Data()
	details, _ := data["agreementDetails"].(map[string]any)
	chains, ok := details["chains"].([]any)
	if !ok {
		return fmt.Errorf("missing V1 chains")
	}
	createdBlock, _ := data["createdBlock"].(int64)
	registryChain, _ := data["registryChainId"].(int64)
	var failures error
	changed := false
	for _, item := range chains {
		chain, _ := item.(map[string]any)
		if chain["id"] != int64(1) {
			continue
		}
		accounts, _ := chain["accounts"].([]any)
		for _, item := range accounts {
			account, _ := item.(map[string]any)
			address := fieldString(account, "address")
			var endBlock int
			switch account["childContractScope"] {
			case string(types.ChildContractScopeAll):
				endBlock = int(head.Uint64())
			case string(types.ChildContractScopeExistingOnly):
				if registryChain != 1 {
					continue
				}
				if createdBlock <= 0 || createdBlock > head.Int64() {
					failures = errors.Join(failures, fmt.Errorf("%s: missing Ethereum scope activation block", address))
					continue
				}
				endBlock = int(createdBlock)
			default:
				continue
			}
			if !common.IsHexAddress(address) {
				failures = errors.Join(failures, fmt.Errorf("invalid Ethereum account %q", address))
				continue
			}
			parent := common.HexToAddress(address)
			code, err := eth.CodeAt(ctx, parent, head)
			if err != nil {
				failures = errors.Join(failures, fmt.Errorf("%s: cannot verify Ethereum contract", address))
				continue
			}
			if len(code) == 0 || (len(code) == 23 && code[0] == 0xef && code[1] == 1 && code[2] == 0) {
				fmt.Printf("::warning::%s has no regular contract code; preserving child list\n", parent.Hex())
				continue
			}
			children, err := client.Deployed(ctx, parent, uint64(endBlock))
			if errors.Is(err, scan.ErrLargeFactory) {
				fmt.Printf("::warning::%s has at least 200 children; preserving embedded child list\n", parent.Hex())
				continue
			}
			if err != nil {
				failures = errors.Join(failures, fmt.Errorf("%s: %w", address, err))
				continue
			}
			scope, err := mergeChildren(account["children"], children)
			if err != nil {
				failures = errors.Join(failures, fmt.Errorf("%s: %w", address, err))
				continue
			}
			slog.Info("Validated child list", "parent", address, "count", len(scope))
			if scope != nil {
				account["children"] = scope
				changed = true
			}

		}
	}
	if changed && !dry {
		_, err := doc.Ref.Update(ctx, []firestore.Update{
			{Path: "agreementDetails.chains", Value: chains},
		}, firestore.LastUpdateTime(doc.UpdateTime))
		failures = errors.Join(failures, err)
	}
	return failures
}

func uploadProtocol(fClient *firestore.Client, protocol types.Protocol, protocolCol string, force bool) (*firestore.DocumentRef, error) {
	// Check if protocol exists
	protocolDocRef := fClient.Collection(protocolCol).Doc(protocol.Slug)
	protocolDoc, err := protocolDocRef.Get(context.Background())
	if err != nil && status.Code(err) != codes.NotFound {
		return nil, fmt.Errorf("firestore.Get: %w", err)
	}

	exists := protocolDoc.Exists()
	if exists && !force {
		return nil, fmt.Errorf("protocol already exists in firestore. Use --force to overwrite")
	}

	slog.Info("Uploading protocol", "protocol", protocol.Name)
	_, err = protocolDocRef.Set(context.Background(), protocol)
	if err != nil {
		return nil, fmt.Errorf("firestore.Set: %w", err)
	}

	return protocolDocRef, nil
}

func osRPCURL(chain int) string {
	return os.Getenv(fmt.Sprintf("RPC_URL_%d", chain))
}

func getChainClient(chain int) (*ethclient.Client, error) {
	rpcUrl := osRPCURL(chain)
	if rpcUrl == "" {
		return nil, fmt.Errorf("Unsupported chain ID %d", chain)
	}

	eClient, err := ethclient.Dial(rpcUrl)
	if err != nil {
		return nil, fmt.Errorf("could not dial RPC for chain %d", chain)
	}
	return eClient, nil
}

func getScanClient(chain int) (scan.Client, error) {
	apiKey := os.Getenv("SCAN_KEY")
	if apiKey == "" {
		return nil, fmt.Errorf("SCAN_KEY is unset")
	}
	scanClient := scan.NewRateLimitedClient(apiKey, chain)
	return scanClient, nil
}

func getCollectionNames(cCtx *cli.Context) (protocolCol string, agreementCol string) {
	protocolCol = ProtocolCollectionName
	agreementCol = AgreementCollectionName

	if !cCtx.Bool("prod") {
		slog.Warn("Running in test mode")
		protocolCol = "test_" + protocolCol
		agreementCol = "test_" + agreementCol
	}

	return protocolCol, agreementCol
}

// Only append new deployments. A disappearing child may signal an incomplete
// response; retain existing records (including names) and surface the issue.
func mergeChildren(old any, addresses []common.Address) ([]any, error) {
	entries, ok := old.([]any)
	if old != nil && !ok {
		return nil, errors.New("invalid saved child list")
	}
	known := make(map[string]bool)
	for _, e := range entries {
		row, _ := e.(map[string]any)
		address := fieldString(row, "address")
		if !common.IsHexAddress(address) {
			return nil, errors.New("invalid saved child address")
		}
		known[strings.ToLower(address)] = true
	}
	result := append([]any{}, entries...)
	for _, addr := range addresses {
		k := strings.ToLower(addr.Hex())
		if !known[k] {
			result = append(result, types.ChildAccountV1{Address: addr.Hex()})
		}
		delete(known, k)
	}
	if len(known) > 0 {
		return nil, fmt.Errorf("index missing %d saved children", len(known))
	}
	if len(result) == len(entries) {
		return nil, nil
	}
	return result, nil
}
