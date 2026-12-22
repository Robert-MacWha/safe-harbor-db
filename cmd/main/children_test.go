package main

import (
	"github.com/ethereum/go-ethereum/common"
	"testing"
)

func TestMergeChildren(t *testing.T) {
	a := common.HexToAddress("0x01")
	b := common.HexToAddress("0x02")
	old := []any{map[string]any{"address": a.Hex(), "name": "existing"}}
	if _, err := mergeChildren(old, []common.Address{b}); err == nil {
		t.Fatal("missing child silently dropped")
	}
	if v, err := mergeChildren(old, []common.Address{a}); err != nil || v != nil {
		t.Fatal("unchanged list would be written")
	}
	if v, err := mergeChildren(old, []common.Address{b, a}); err != nil || len(v) != 2 || v[0].(map[string]any)["name"] != "existing" {
		t.Fatal("existing metadata lost")
	}
}
