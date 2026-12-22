package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/ethereum/go-ethereum/common"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestDeployed(t *testing.T) {
	parent := common.HexToAddress("0x01")
	child := common.HexToAddress("0x02")
	good := trace{parent.Hex(), "create", child.Hex(), "44", "0"}
	large := []trace{}
	for i := 1; i <= 200; i++ {
		large = append(large, trace{parent.Hex(), "create2", fmt.Sprintf("0x%040x", i+10), "44", "0"})
	}
	for _, tc := range []struct {
		name    string
		rows    []trace
		wantErr bool
		wantLen int
	}{
		{"direct only", []trace{good, good, {child.Hex(), "create", parent.Hex(), "44", "0"}, {parent.Hex(), "create2", "", "44", "1"}, {parent.Hex(), "call", "", "44", "0"}}, false, 1},
		{"out of scope", []trace{{parent.Hex(), "create", child.Hex(), "45", "0"}}, true, 0},
		{"truncated", nil, true, 0},
		{"invalid", []trace{{parent.Hex(), "create", "", "44", "0"}}, true, 0},
		{"large", large, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := NewRateLimitedClient("fake", 1)
			c.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				q := r.URL.Query()
				if q.Get("address") != parent.Hex() || q.Get("endblock") != "44" || q.Get("action") != "txlistinternal" {
					t.Fatal("invalid request")
				}
				body, _ := json.Marshal(map[string]any{"result": tc.rows, "status": "1"})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			})
			got, err := c.Deployed(context.Background(), parent, 44)
			if (err != nil) != tc.wantErr || len(got) != tc.wantLen {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}
