package defiliama

import (
	"SHDB/pkg/types"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"time"
)

var client = &http.Client{Timeout: 20 * time.Second}

type HTTPError struct {
	Path   string
	Status int
}

func (e HTTPError) Error() string {
	return fmt.Sprintf("DeFiLlama %s returned HTTP %d", e.Path, e.Status)
}

type protocolDetail struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Logo    string `json:"logo"`
	Twitter string `json:"twitter"`
}

type protocolCategory struct {
	Twitter  string `json:"twitter"`
	Category string `json:"category"`
}

func getJSON(path string, target any) error {
	resp, err := client.Get("https://api.llama.fi/" + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return HTTPError{Path: path, Status: resp.StatusCode}
	}
	decoder := json.NewDecoder(resp.Body)
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return fmt.Errorf("unexpected data after DeFiLlama %s response", path)
	}
	return nil
}

func GetTvl(slug string) (float64, error) {
	var value *float64
	if err := getJSON("tvl/"+url.PathEscape(slug), &value); err != nil {
		return 0, err
	}
	if value == nil || *value < 0 || math.IsInf(*value, 0) || math.IsNaN(*value) {
		return 0, fmt.Errorf("DeFiLlama returned an invalid TVL for %s", slug)
	}
	return *value, nil
}

func GetProtocol(slug string) (types.Protocol, error) {
	protocol, err := GetMetadata(slug)
	if err != nil {
		return types.Protocol{}, err
	}
	protocol.TVL, err = GetTvl(slug)
	return protocol, err
}

func GetMetadata(slug string) (types.Protocol, error) {
	var details protocolDetail
	if err := getJSON("protocol/"+url.PathEscape(slug), &details); err != nil {
		return types.Protocol{}, err
	}
	if details.Name == "" {
		return types.Protocol{}, fmt.Errorf("DeFiLlama returned no protocol name for %s", slug)
	}
	return types.Protocol{
		Name: details.Name, Slug: slug, Website: details.URL,
		Icon: details.Logo, Category: getProtocolCategory(details.Twitter),
	}, nil
}

func getProtocolCategory(twitter string) string {
	if twitter == "" {
		return ""
	}
	var protocols []protocolCategory
	if err := getJSON("protocols", &protocols); err != nil {
		return ""
	}
	category := ""
	for _, p := range protocols {
		if p.Twitter == twitter {
			if category != "" {
				return "Multiple"
			}
			category = p.Category
		}
	}
	return category
}
