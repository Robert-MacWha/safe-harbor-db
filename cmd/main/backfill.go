package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/urfave/cli/v2"
)

func originalDatesCommand() *cli.Command {
	return &cli.Command{
		Name:   "backfill-original-adoption-dates",
		Usage:  "Print original adoption date updates from a ledger and public Firestore exports",
		Action: runOriginalDates,
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "dry-run", Usage: "Print the proposed updates"},
			&cli.StringFlag{Name: "ledger", Required: true},
			&cli.StringFlag{Name: "agreements", Required: true},
			&cli.StringFlag{Name: "protocols", Required: true},
		},
	}
}

type snapshotField struct {
	StringValue    string
	IntegerValue   string
	TimestampValue string
	ReferenceValue string
}

type snapshotDocument struct {
	Name   string
	Fields map[string]snapshotField
}

func (d snapshotDocument) path() string {
	_, path, _ := strings.Cut(d.Name, "/documents/")
	return path
}

func readSnapshot(path, collection string) ([]snapshotDocument, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var export struct {
		Documents     []snapshotDocument
		NextPageToken string
	}
	if err := json.Unmarshal(body, &export); err != nil {
		return nil, err
	}
	if len(export.Documents) == 0 || export.NextPageToken != "" {
		return nil, fmt.Errorf("%s must be a complete %s export", path, collection)
	}
	for _, doc := range export.Documents {
		if !strings.HasPrefix(doc.path(), collection+"/") {
			return nil, fmt.Errorf("unexpected document %q in %s", doc.Name, path)
		}
	}
	return export.Documents, nil
}

type ledgerRegistration struct {
	Chain, Tx, Address string
	RowID, FirstRowID  string
	Entity             string
	First              time.Time
}

func readLedgerRegistrations(path string) ([]ledgerRegistration, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	rows, err := csv.NewReader(file).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(rows) < 2 {
		return nil, fmt.Errorf("ledger is empty")
	}
	columns := make(map[string]int)
	for _, field := range []string{"network", "registry_chain_caip2", "registration_tx", "agreement_address", "row_id", "entity_first_adoption_row_id", "entity_first_adoption_date_utc"} {
		i := slices.Index(rows[0], field)
		if i == -1 {
			return nil, fmt.Errorf("ledger is missing %s", field)
		}
		columns[field] = i
	}
	var registrations []ledgerRegistration
	for _, row := range rows[1:] {
		value := func(field string) string { return row[columns[field]] }
		if value("network") != "mainnet" || value("entity_first_adoption_date_utc") == "" || value("registration_tx") == "" {
			continue
		}
		first, err := time.Parse(time.DateOnly, value("entity_first_adoption_date_utc"))
		if err != nil {
			return nil, err
		}
		firstID := value("entity_first_adoption_row_id")
		parts := strings.Split(firstID, "/")
		if len(parts) != 5 || !strings.HasPrefix(parts[0], "eip155:") {
			return nil, fmt.Errorf("invalid first-adoption ledger row ID %q", firstID)
		}
		entity := strings.TrimPrefix(parts[0], "eip155:") + "-" + strings.ToLower(parts[2])
		registrations = append(registrations, ledgerRegistration{
			Entity:     entity,
			Chain:      value("registry_chain_caip2"),
			Tx:         value("registration_tx"),
			Address:    value("agreement_address"),
			RowID:      value("row_id"),
			FirstRowID: value("entity_first_adoption_row_id"),
			First:      first,
		})
	}
	return registrations, nil
}

func runOriginalDates(cCtx *cli.Context) error {
	cCtx.App.Metadata["dry-run"] = true
	if !cCtx.Bool("dry-run") {
		return fmt.Errorf("original adoption date planning requires --dry-run")
	}
	ledger, err := readLedgerRegistrations(cCtx.String("ledger"))
	if err != nil {
		return err
	}
	agreements, err := readSnapshot(cCtx.String("agreements"), AgreementCollectionName)
	if err != nil {
		return err
	}
	protocols, err := readSnapshot(cCtx.String("protocols"), ProtocolCollectionName)
	if err != nil {
		return err
	}

	type firstDateChange struct {
		documentChange
		MatchedLedgerRow string `json:"matchedLedgerRow"`
		FirstLedgerRow   string `json:"firstLedgerRow"`
	}
	type skippedDocument struct {
		Document string `json:"document"`
		Reason   string `json:"reason"`
	}
	type dateConflict struct {
		Document       string    `json:"document"`
		Stored         time.Time `json:"stored"`
		Ledger         time.Time `json:"ledger"`
		FirstLedgerRow string    `json:"firstLedgerRow"`
	}
	out := struct {
		Writes    []firstDateChange `json:"writes"`
		Conflicts []dateConflict    `json:"conflicts"`
		Skipped   []skippedDocument `json:"skipped"`
	}{Writes: []firstDateChange{}, Skipped: []skippedDocument{}, Conflicts: []dateConflict{}}

	matched := make(map[string]ledgerRegistration)
	appendChange := func(doc snapshotDocument, row ledgerRegistration) error {
		first := row.First
		if entity := doc.Fields["adoptionEntity"].StringValue; entity != "" && entity != row.Entity {
			out.Skipped = append(out.Skipped, skippedDocument{doc.path(), "stored entity conflicts with the ledger; review before updating"})
			return nil
		}
		operation := "update_if_original_date_absent"
		if existing := doc.Fields["original_adoption_date"].TimestampValue; existing != "" {
			previous, err := time.Parse(time.RFC3339Nano, existing)
			if err != nil {
				return fmt.Errorf("%s: %w", doc.path(), err)
			}
			if !previous.Equal(first) {
				out.Conflicts = append(out.Conflicts, dateConflict{doc.path(), previous, first, row.FirstRowID})
				return nil
			}
			if doc.Fields["adoptionEntity"].StringValue == row.Entity {
				out.Skipped = append(out.Skipped, skippedDocument{doc.path(), "already has the ledger date and entity"})
				return nil
			}
			operation = "update_if_original_date_matches"
		}
		out.Writes = append(out.Writes, firstDateChange{
			documentChange:   documentChange{Document: doc.path(), Operation: operation, Fields: map[string]any{"original_adoption_date": first, "adoptionEntity": row.Entity}},
			MatchedLedgerRow: row.RowID,
			FirstLedgerRow:   row.FirstRowID,
		})
		return nil
	}
	for _, doc := range agreements {
		chain := "eip155:" + doc.Fields["registryChainId"].IntegerValue
		tx := doc.Fields["registryTransaction"].StringValue
		address := doc.Fields["agreementAddress"].StringValue
		if tx == "" || address == "" {
			out.Skipped = append(out.Skipped, skippedDocument{doc.path(), "no stored registration transaction and agreement address"})
			continue
		}
		var row ledgerRegistration
		for _, candidate := range ledger {
			if candidate.Chain != chain || !strings.EqualFold(candidate.Tx, tx) || !strings.EqualFold(candidate.Address, address) {
				continue
			}
			if row.RowID != "" {
				return fmt.Errorf("ambiguous registry match for %s", doc.path())
			}
			row = candidate
		}
		if row.RowID == "" {
			out.Skipped = append(out.Skipped, skippedDocument{doc.path(), "no matching production registration in the ledger"})
			continue
		}
		matched[doc.Name] = row
		if err := appendChange(doc, row); err != nil {
			return err
		}
	}
	for _, doc := range protocols {
		ref := doc.Fields["safeHarborAgreement"].ReferenceValue
		row, ok := matched[ref]
		if !ok {
			out.Skipped = append(out.Skipped, skippedDocument{doc.path(), "no agreement reference matched to a production registration"})
			continue
		}
		if err := appendChange(doc, row); err != nil {
			return err
		}
	}
	return printDocumentChanges(cCtx.App.Writer, out)
}
