package main

import (
	"SHDB/pkg/config"
	_ "embed"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

//go:embed registry_checkpoints.csv
var checkpointCSV string

type checkpointRegistration struct {
	adopter common.Address
	log     types.Log
	pending bool
}

type registryCheckpoint struct {
	through       uint64
	completeFrom  uint64
	registrations []checkpointRegistration
}

var registryCheckpoints = loadCheckpoints()

func loadCheckpoints() map[string]registryCheckpoint {
	reader := csv.NewReader(strings.NewReader(checkpointCSV))
	reader.FieldsPerRecord = -1
	rows, err := reader.ReadAll()
	if err != nil {
		panic(err)
	}
	result := make(map[string]registryCheckpoint)
	var key string
	var checkpoint registryCheckpoint
	number := func(value string) uint64 {
		n, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			panic(err)
		}
		return n
	}
	for _, row := range rows {
		if row[0] == "checkpoint" {
			if key != "" {
				result[key] = checkpoint
			}
			key = row[1] + "-" + row[2]
			checkpoint = registryCheckpoint{through: number(row[3]), completeFrom: number(row[4])}
			continue
		}
		if row[0] != "registration" {
			panic(fmt.Sprintf("unknown registry checkpoint row %q", row[0]))
		}
		checkpoint.registrations = append(checkpoint.registrations, checkpointRegistration{
			adopter: common.HexToAddress(row[1]),
			log:     types.Log{BlockNumber: number(row[2]), TxHash: common.HexToHash(row[3]), Index: uint(number(row[4]))},
			pending: row[5] == "pending",
		})
	}
	result[key] = checkpoint
	return result
}

func checkpointFor(registry config.Registry) registryCheckpoint {
	return registryCheckpoints[registryCursorID(registry)]
}

func laterLog(a, b *types.Log) *types.Log {
	if a == nil || b != nil && (b.BlockNumber > a.BlockNumber || b.BlockNumber == a.BlockNumber && b.Index > a.Index) {
		return b
	}
	return a
}

func (c registryCheckpoint) latest(adopter common.Address, first, last, lastIndex uint64) *types.Log {
	var latest *types.Log
	for _, event := range c.registrations {
		log := event.log
		if event.adopter == adopter && log.BlockNumber >= first && log.BlockNumber <= last &&
			(log.BlockNumber < last || uint64(log.Index) <= lastIndex) {
			latest = laterLog(latest, &log)
		}
	}
	return latest
}
