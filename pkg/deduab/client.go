package deduab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

type Deployed struct {
	Address     string `json:"address"`
	BlockNumber int    `json:"block_number"`
	Name        string `json:"name"`
}

type Client struct {
	http *http.Client
}

func NewClient() *Client {
	return &Client{http: &http.Client{Timeout: 15 * time.Second}}
}

func (c Client) GetDeployed(ctx context.Context, address string, blockNumber int, txIndex int, vmStepStart int, limit int) ([]Deployed, error) {
	url := fmt.Sprintf(
		"https://api.dedaub.com/api/account/ethereum/%s/deployed?block_number=%d&tx_index=%d&vm_step_start=%d&limit=%d",
		address, blockNumber, txIndex, vmStepStart, limit,
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http.Get: %w", err)
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	var deployed []Deployed
	if err := json.NewDecoder(resp.Body).Decode(&deployed); err != nil {
		return nil, fmt.Errorf("json.Decode: %w", err)
	}

	return deployed, nil
}
