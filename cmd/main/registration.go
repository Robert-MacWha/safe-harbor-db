package main

import (
	"SHDB/pkg/config"
	"SHDB/pkg/contracts/safeharbor"
	"SHDB/pkg/contracts/safeharbor_v3"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

var adoptionTopics = map[int]common.Hash{
	1: crypto.Keccak256Hash([]byte("SafeHarborAdoption(address,address,address)")),
	2: crypto.Keccak256Hash([]byte("SafeHarborAdoption(address,address,address)")),
	3: crypto.Keccak256Hash([]byte("SafeHarborAdoption(address,address)")),
}

var migrationTopic = crypto.Keccak256Hash([]byte("LegacyDataMigrated(address,uint256)"))

type registration struct {
	Registry        config.Registry
	Log             types.Log
	Adopter         common.Address
	Agreement       common.Address
	Timestamp       time.Time
	Migration       bool
	MigrationSource common.Address
}

func (r registration) ID() string {
	return fmt.Sprintf("%d-%s-%s-%d", r.Registry.Chain, r.Registry.Address, r.Log.TxHash.Hex(), r.Log.Index)
}

func (r registration) adopterKey() string {
	return fmt.Sprintf("%d-%s", r.Registry.Chain, strings.ToLower(r.Adopter.Hex()))
}

func (r registration) entityKey() string {
	key := r.adopterKey()
	if entity := entityAliases[key]; entity != "" {
		return entity
	}
	return key
}

func (r registration) fields() map[string]any {
	fields := map[string]any{
		"agreementAddress":        r.Agreement.Hex(),
		"adoptionEntity":          r.entityKey(),
		"createdAt":               r.Timestamp,
		"createdBlock":            int64(r.Log.BlockNumber),
		"registrationBlock":       int64(r.Log.BlockNumber),
		"registrationBlockHash":   r.Log.BlockHash.Hex(),
		"registrationChain":       fmt.Sprintf("eip155:%d", r.Registry.Chain),
		"registrationTimestamp":   r.Timestamp,
		"registryAddress":         r.Registry.Contract().Hex(),
		"registryAdopter":         r.Adopter.Hex(),
		"registryChainId":         r.Registry.Chain,
		"registryLogIndex":        int64(r.Log.Index),
		"registryMigration":       r.Migration,
		"registryTransaction":     r.Log.TxHash.Hex(),
		"registryVersion":         r.Registry.Version,
		"registryContractVersion": r.Registry.ContractVersion(),
	}
	if r.Migration {
		fields["migrationSourceRegistry"] = r.MigrationSource.Hex()
	}
	return fields
}

func parseRegistration(registry config.Registry, log types.Log) (registration, error) {
	result := registration{Registry: registry, Log: log}
	if registry.Version != 3 && registry.Version != 1 && registry.Version != 2 {
		return result, fmt.Errorf("unsupported registry version %d", registry.Version)
	}
	if log.Removed || log.Address != registry.Contract() || len(log.Topics) != 2 || log.Topics[0] != adoptionTopics[registry.Version] {
		return result, fmt.Errorf("unexpected adoption log %s/%d from %s", log.TxHash, log.Index, log.Address)
	}
	if registry.Version == 3 {
		filterer, err := safeharbor_v3.NewSafeHarborV3Filterer(registry.Contract(), nil)
		if err != nil {
			return result, err
		}
		event, err := filterer.ParseSafeHarborAdoption(log)
		if err != nil {
			return result, err
		}
		result.Adopter, result.Agreement = event.Adopter, event.AgreementAddress
	} else {
		filterer, err := safeharbor.NewSafeharborFilterer(registry.Contract(), nil)
		if err != nil {
			return result, err
		}
		event, err := filterer.ParseSafeHarborAdoption(log)
		if err != nil {
			return result, err
		}
		result.Adopter, result.Agreement = event.Entity, event.NewDetails
	}
	return result, nil
}

func validatedReceipt(ctx context.Context, client *ethclient.Client, hash common.Hash) (*types.Receipt, error) {
	receipt, err := client.TransactionReceipt(ctx, hash)
	if err != nil {
		return nil, rpcFailure("read receipt", err)
	}
	if receipt.Status != types.ReceiptStatusSuccessful || receipt.TxHash != hash || receipt.BlockNumber == nil || receipt.BlockHash == (common.Hash{}) {
		return nil, fmt.Errorf("invalid or unsuccessful receipt %s", hash)
	}
	return receipt, nil
}

func validateRegistration(ctx context.Context, client *ethclient.Client, receipt *types.Receipt, candidate types.Log, registry config.Registry) (registration, error) {
	if candidate.TxHash != receipt.TxHash || candidate.BlockHash != receipt.BlockHash ||
		candidate.BlockNumber != receipt.BlockNumber.Uint64() || candidate.TxIndex != receipt.TransactionIndex {
		return registration{}, fmt.Errorf("adoption log %s/%d does not match its receipt", candidate.TxHash, candidate.Index)
	}
	matched := false
	var migrationSource common.Address
	for _, log := range receipt.Logs {
		if log == nil {
			continue
		}
		if log.Index == candidate.Index && log.Address == candidate.Address && log.TxHash == candidate.TxHash &&
			log.BlockHash == candidate.BlockHash && log.BlockNumber == candidate.BlockNumber && log.TxIndex == candidate.TxIndex &&
			!log.Removed && slices.Equal(log.Topics, candidate.Topics) && bytes.Equal(log.Data, candidate.Data) {
			matched = true
		}
		if registry.Version == 3 && candidate.BlockNumber == registry.FirstBlock && log.Index > candidate.Index &&
			log.Address == candidate.Address && len(log.Topics) == 2 && log.Topics[0] == migrationTopic {
			migrationSource = common.BytesToAddress(log.Topics[1].Bytes())
		}
	}
	if !matched {
		return registration{}, fmt.Errorf("adoption log %s/%d missing from its successful receipt", candidate.TxHash, candidate.Index)
	}

	result, err := parseRegistration(registry, candidate)
	if err != nil {
		return result, err
	}
	var block *struct {
		Hash      common.Hash
		Number    hexutil.Uint64
		Timestamp *hexutil.Uint64
	}
	err = client.Client().CallContext(ctx, &block, "eth_getBlockByNumber", hexutil.EncodeBig(receipt.BlockNumber), false)
	if err != nil {
		return result, rpcFailure("read receipt block", err)
	}
	if block == nil || block.Timestamp == nil || block.Hash != receipt.BlockHash || uint64(block.Number) != candidate.BlockNumber {
		return result, fmt.Errorf("receipt %s is outside the canonical block", receipt.TxHash)
	}
	result.Timestamp = time.Unix(int64(*block.Timestamp), 0).UTC()
	result.MigrationSource = migrationSource
	result.Migration = migrationSource != (common.Address{})
	return result, nil
}

func registrationFromIndexedLog(ctx context.Context, client *ethclient.Client, receipt *types.Receipt, indexed types.Log, registry config.Registry) (registration, error) {
	for _, log := range receipt.Logs {
		if log != nil && log.Index == indexed.Index && log.BlockNumber == indexed.BlockNumber && (indexed.BlockHash == (common.Hash{}) || log.BlockHash == indexed.BlockHash) {
			return validateRegistration(ctx, client, receipt, *log, registry)
		}
	}
	return registration{}, fmt.Errorf("indexed log %s/%d is missing from its receipt", indexed.TxHash, indexed.Index)
}

func checkedChainClient(ctx context.Context, chain int, publicDryRun bool) (*ethclient.Client, error) {
	return dialChain(ctx, chain, publicDryRun, nil)
}

func dialChain(ctx context.Context, chain int, publicDryRun bool, transport *rpcTransport) (*ethclient.Client, error) {
	endpoint := osRPCURL(chain)
	if chain == 1 && publicDryRun && endpoint == "" {
		endpoint = "https://mainnet.gateway.tenderly.co"
	}
	if endpoint == "" {
		return nil, fmt.Errorf("RPC_URL_%d is unset", chain)
	}
	return dialRPC(ctx, chain, endpoint, transport)
}

func dialRPC(ctx context.Context, chain int, endpoint string, transport *rpcTransport) (*ethclient.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	if transport == nil {
		var err error
		transport, err = chainRPCTransport(chain)
		if err != nil {
			return nil, err
		}
	}
	if !strings.HasPrefix(endpoint, "https://") && !strings.HasPrefix(endpoint, "http://") {
		return nil, fmt.Errorf("RPC_URL_%d must use HTTP or HTTPS for retry and pacing", chain)
	}
	rpcClient, err := rpc.DialOptions(ctx, endpoint, rpc.WithHTTPClient(&http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}))
	if err != nil {
		return nil, fmt.Errorf("could not dial RPC for chain %d", chain)
	}
	client := ethclient.NewClient(rpcClient)
	id, err := client.ChainID(ctx)
	if err != nil {
		client.Close()
		return nil, rpcFailure(fmt.Sprintf("read RPC chain ID for %d", chain), err)
	}
	if id == nil || id.Cmp(big.NewInt(int64(chain))) != 0 {
		client.Close()
		return nil, fmt.Errorf("RPC for chain %d returned chain %v", chain, id)
	}
	return client, nil
}

func rpcFailure(operation string, err error) error {
	var httpErr rpc.HTTPError
	var rpcErr rpc.Error
	var exhausted *rpcRetriesExhausted
	switch {
	case errors.Is(err, errRPCRequestBudget):
		return fmt.Errorf("%s: %w", operation, errRPCRequestBudget)
	case errors.As(err, &exhausted):
		return fmt.Errorf("%s: %w", operation, exhausted)
	case errors.As(err, &httpErr):
		return fmt.Errorf("%s: RPC HTTP status %d", operation, httpErr.StatusCode)
	case errors.Is(err, ethereum.NotFound):
		return fmt.Errorf("%s: RPC result not found", operation)
	case errors.As(err, &rpcErr):
		return fmt.Errorf("%s: RPC error code %d", operation, rpcErr.ErrorCode())
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%s: %w", operation, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s: %w", operation, errRPCDeadline)
	default:
		return fmt.Errorf("%s: RPC request failed", operation)
	}
}

func stableBlock(ctx context.Context, client *ethclient.Client) (*types.Header, error) {
	headCtx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	head, err := client.HeaderByNumber(headCtx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err == nil {
		return head, nil
	}
	var httpErr rpc.HTTPError
	var exhausted *rpcRetriesExhausted
	if errors.As(err, &httpErr) || errors.As(err, &exhausted) || retryableRPCTransport(err) || headCtx.Err() != nil || errors.Is(err, errRPCRequestBudget) {
		return nil, rpcFailure("read finalized block", err)
	}
	latest, err := client.BlockNumber(headCtx)
	if err != nil {
		return nil, rpcFailure("read latest block", err)
	}
	if latest < 128 {
		return nil, fmt.Errorf("chain head is too low for the confirmation margin")
	}
	head, err = client.HeaderByNumber(headCtx, new(big.Int).SetUint64(latest-128))
	if err != nil {
		return nil, rpcFailure("read confirmed block", err)
	}
	return head, nil
}

var errHistoricalRegistration = errors.New("historical or withdrawn registration")
var errOverlappingRegistry = errors.New("registry scope needs review")

func registryPointer(opts *bind.CallOpts, client *ethclient.Client, registry config.Registry, adopter common.Address) (common.Address, error) {
	contract, err := safeharbor_v3.NewSafeHarborV3Caller(registry.Contract(), client)
	if err != nil {
		return common.Address{}, err
	}
	address, err := contract.GetAgreement(opts, adopter)
	if err == nil {
		return address, nil
	}
	var dataErr rpc.DataError
	var data []byte
	if errors.As(err, &dataErr) {
		if raw, ok := dataErr.ErrorData().(string); ok {
			data, _ = hexutil.Decode(raw)
		}
	}
	if bytes.Equal(data, crypto.Keccak256([]byte("SafeHarborRegistry__NoAgreement()"))[:4]) ||
		bytes.Equal(data, crypto.Keccak256([]byte("NoAgreement()"))[:4]) {
		return common.Address{}, nil
	}
	return common.Address{}, rpcFailure("read registry pointer", err)
}

const allLogIndices = ^uint64(0)

func precedingLogPosition(log types.Log) (uint64, uint64) {
	if log.Index == 0 {
		return log.BlockNumber - 1, allLogIndices
	}
	return log.BlockNumber, uint64(log.Index - 1)
}

func latestAdoptionLog(ctx context.Context, client *ethclient.Client, registry config.Registry, adopter common.Address, first, last, lastIndex uint64) (*types.Log, error) {
	bound := last
	width := last - first + 1
	for last >= first {
		start := max(first, last-min(last, width-1))
		callCtx, cancel := context.WithTimeout(ctx, 75*time.Second)
		logs, err := client.FilterLogs(callCtx, ethereum.FilterQuery{
			FromBlock: new(big.Int).SetUint64(start),
			ToBlock:   new(big.Int).SetUint64(last),
			Addresses: []common.Address{registry.Contract()},
			Topics:    [][]common.Hash{{adoptionTopics[registry.Version]}, {common.BytesToHash(adopter.Bytes())}},
		})
		cancel()
		if err != nil {
			if last > start && isRangeError(err) {
				width = max(1, (last-start+1)/2)
				continue
			}
			return nil, rpcFailure(fmt.Sprintf("read adoption history for %d/%s blocks %d–%d", registry.Chain, registry.Address, start, last), err)
		}
		var latest *types.Log
		for _, log := range logs {
			if log.Removed || log.BlockNumber == bound && uint64(log.Index) > lastIndex {
				continue
			}
			if _, err := parseRegistration(registry, log); err != nil {
				return nil, err
			}
			if log.Topics[1] != common.BytesToHash(adopter.Bytes()) || log.BlockNumber < start || log.BlockNumber > last {
				return nil, fmt.Errorf("RPC returned a registry log outside the requested adopter or block range")
			}
			if latest == nil || log.BlockNumber > latest.BlockNumber || log.BlockNumber == latest.BlockNumber && log.Index > latest.Index {
				value := log
				latest = &value
			}
		}
		if latest != nil || start == first {
			return latest, nil
		}
		last = start - 1
	}
	return nil, nil
}

type registrationLookup func(context.Context, config.Registry, common.Address, uint64, uint64, uint64) (*types.Log, error)

func rpcRegistrationLookup(client *ethclient.Client) registrationLookup {
	return func(ctx context.Context, registry config.Registry, adopter common.Address, first, last, lastIndex uint64) (*types.Log, error) {
		return latestAdoptionLog(ctx, client, registry, adopter, first, last, lastIndex)
	}
}

func requireCurrentRegistration(ctx context.Context, client *ethclient.Client, head *types.Header, event registration, lookup registrationLookup) error {
	if event.Log.BlockNumber > head.Number.Uint64() {
		return fmt.Errorf("registration block %d is above stable head %d", event.Log.BlockNumber, head.Number)
	}
	opts := &bind.CallOpts{Context: ctx, BlockNumber: head.Number}
	current, err := registryPointer(opts, client, event.Registry, event.Adopter)
	if err != nil {
		return err
	}
	if current != event.Agreement {
		return fmt.Errorf("%w: selected %s; current registry pointer is %s", errHistoricalRegistration, event.Agreement, current)
	}
	for _, registry := range config.DiscoveryRegistries {
		if event.Registry.Version == 3 || registry.Version != 3 || registry.Chain != event.Registry.Chain || registry.FirstBlock > head.Number.Uint64() {
			continue
		}
		pointer, err := registryPointer(opts, client, registry, event.Adopter)
		if err != nil {
			return err
		}
		if pointer == event.Agreement {
			return fmt.Errorf("%w: V3 is effective for adopter %s", errHistoricalRegistration, event.Adopter)
		}
		migrated, err := lookup(ctx, registry, event.Adopter, registry.FirstBlock, registry.FirstBlock, allLogIndices)
		if err != nil {
			return err
		}
		if migrated != nil {
			receipt, err := validatedReceipt(ctx, client, migrated.TxHash)
			if err != nil {
				return err
			}
			copied, err := registrationFromIndexedLog(ctx, client, receipt, *migrated, registry)
			if err != nil {
				return err
			}
			if copied.Migration && copied.Agreement == event.Agreement && !independentLegacyScope(event, pointer) {
				return fmt.Errorf("%w: V3 replaced or withdrew the migrated agreement for adopter %s", errHistoricalRegistration, event.Adopter)
			}
		}
		if pointer == (common.Address{}) && !independentLegacyScope(event, pointer) {
			latestV3, err := lookup(ctx, registry, event.Adopter, registry.FirstBlock, head.Number.Uint64(), allLogIndices)
			if err != nil {
				return err
			}
			if latestV3 != nil {
				block, index := precedingLogPosition(*latestV3)
				prior, err := lookup(ctx, registry, event.Adopter, registry.FirstBlock, block, index)
				if err != nil {
					return err
				}
				if prior != nil {
					receipt, err := validatedReceipt(ctx, client, prior.TxHash)
					if err != nil {
						return err
					}
					predecessor, err := registrationFromIndexedLog(ctx, client, receipt, *prior, registry)
					if err != nil {
						return err
					}
					if predecessor.Agreement == event.Agreement {
						return fmt.Errorf("%w: V3 withdrew this agreement", errHistoricalRegistration)
					}
				}
			}
		}
		if pointer != (common.Address{}) && !independentLegacyScope(event, pointer) {
			return fmt.Errorf("%w: V3 has a different agreement for adopter %s", errOverlappingRegistry, event.Adopter)
		}
	}
	latest, err := lookup(ctx, event.Registry, event.Adopter, event.Log.BlockNumber, head.Number.Uint64(), allLogIndices)
	if err != nil {
		return err
	}
	if latest == nil {
		return fmt.Errorf("provider or index omitted the selected adoption from registry log history")
	}
	if latest.TxHash != event.Log.TxHash || latest.Index != event.Log.Index || latest.BlockNumber != event.Log.BlockNumber ||
		latest.BlockHash != (common.Hash{}) && latest.BlockHash != event.Log.BlockHash {
		return fmt.Errorf("%w: latest registry event is %s/%d", errHistoricalRegistration, latest.TxHash, latest.Index)
	}
	return nil
}

func independentLegacyScope(event registration, pointer common.Address) bool {
	return event.Registry.Chain == 1 && event.Registry.Version == 1 &&
		event.Log.TxHash == common.HexToHash("0x40313d1cccb9f3553a97e1b5d4c43e07cf3b538d7539976fdc6964949ea74b88") &&
		event.Adopter == common.HexToAddress("0x926df14a23be491164dcf93f4c468a50ef659d5b") &&
		event.Agreement == common.HexToAddress("0x2fac2f55cbb6fadacade169466eaeff078017e23") &&
		pointer == common.HexToAddress("0x7fb1970f81acaa1a39f55c92609ce729b0d6f1c0")
}
