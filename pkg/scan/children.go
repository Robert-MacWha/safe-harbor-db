package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

var ErrLargeFactory = errors.New("factory exceeds embedded child list budget")

const pageSize = 500

type trace struct {
	From, Type, ContractAddress, BlockNumber, IsError string
}

// Deployed reads successful direct CREATE/CREATE2 traces from an Ethereum
// contract. Never publish partial results, including at the index page limit.
func (c *RateLimitedClient) Deployed(ctx context.Context, parent common.Address, end uint64) ([]common.Address, error) {
	if c.apiKey == "" || c.chainID != 1 || end == 0 {
		return nil, errors.New("Ethereum chain, SCAN_KEY and end block required")
	}
	children := []common.Address{}
	seen := map[common.Address]bool{}
	for page := 1; page <= 20; page++ {
		rows, err := c.tracePage(ctx, parent, end, page)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			block, e := strconv.ParseUint(r.BlockNumber, 10, 64)
			if e != nil || block == 0 || block > end || !common.IsHexAddress(r.From) || r.Type == "" || (r.IsError != "0" && r.IsError != "1") {
				return nil, errors.New("invalid internal transaction")
			}
			if common.HexToAddress(r.From) != parent || r.IsError == "1" {
				continue
			}
			if !strings.EqualFold(r.Type, "create") && !strings.EqualFold(r.Type, "create2") {
				continue
			}
			addr := common.HexToAddress(r.ContractAddress)
			if !common.IsHexAddress(r.ContractAddress) || addr == (common.Address{}) {
				return nil, errors.New("missing created contract address")
			}
			if !seen[addr] {
				children = append(children, addr)
				seen[addr] = true
			}
			if len(children) >= 200 {
				return nil, ErrLargeFactory
			}
		}
		if len(rows) < pageSize {
			return children, nil
		}
	}
	return nil, errors.New("Etherscan internal transaction window exhausted")
}

func (c *RateLimitedClient) tracePage(ctx context.Context, parent common.Address, end uint64, page int) ([]trace, error) {
	q := url.Values{"module": {"account"}, "action": {"txlistinternal"}, "chainid": {"1"}, "address": {parent.Hex()}, "startblock": {"0"}, "endblock": {fmt.Sprint(end)}, "page": {fmt.Sprint(page)}, "offset": {fmt.Sprint(pageSize)}, "sort": {"desc"}, "apikey": {c.apiKey}}
	// Historical endpoints allow two calls per second. Never log request URLs.
	for attempt := 1; attempt <= 3; attempt++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * 550 * time.Millisecond):
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.etherscan.io/v2/api?"+q.Encode(), nil)
		if err != nil {
			return nil, errors.New("invalid Etherscan request")
		}
		resp, err := c.client.Do(req)
		if err != nil {
			continue
		}
		var reply EtherscanV2Response
		err = json.NewDecoder(resp.Body).Decode(&reply)
		resp.Body.Close()
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			continue
		}
		if resp.StatusCode != 200 || err != nil {
			return nil, fmt.Errorf("invalid Etherscan response (HTTP %d)", resp.StatusCode)
		}
		var rows []trace
		if reply.Status == "0" && reply.Message == "No transactions found" && string(reply.Result) == "[]" {
			return []trace{}, nil
		}
		if reply.Status != "1" {
			if strings.Contains(strings.ToLower(string(reply.Result)), "rate limit") {
				continue
			}
			return nil, errors.New("Etherscan rejected internal transactions query; check SCAN_KEY and query limits")
		}
		if json.Unmarshal(reply.Result, &rows) != nil || rows == nil || len(rows) > pageSize {
			return nil, errors.New("invalid Etherscan internal transactions")
		}
		return rows, nil
	}
	return nil, errors.New("Etherscan unavailable after three attempts")
}
