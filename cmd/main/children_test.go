package main

import (
	"SHDB/pkg/types"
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

func TestActiveV1Agreements(t *testing.T) {
	versions := map[string]string{"older": string(types.SealV1), "current": string(types.SealV1), "new": "SEAL-V3"}
	selected, err := activeV1Agreements(map[string]string{"a": "current", "b": "current", "c": "new"}, versions)
	if err != nil || len(selected) != 1 || !selected["current"] {
		t.Fatal(selected, err)
	}
	for _, refs := range []map[string]string{nil, {"a": "missing"}, {"a": "new"}, {"a": "current", "b": ""}} {
		if _, err := activeV1Agreements(refs, versions); err == nil {
			t.Fatal("invalid selection accepted")
		}
	}
}
