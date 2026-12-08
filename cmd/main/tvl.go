package main

import (
	"SHDB/pkg/defiliama"
	"SHDB/pkg/firebase"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/joho/godotenv"
	"github.com/urfave/cli/v2"
)

func tvlIncludedIn(slug string) string {
	if slug == "boros" {
		return "pendle"
	}
	return ""
}

func runRefreshTvl(cCtx *cli.Context) error {
	_ = godotenv.Load()
	protocolCol, _ := getCollectionNames(cCtx)
	db, err := firebase.NewFirestoreClient()
	if err != nil {
		return err
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(cCtx.Context, 30*time.Minute)
	defer cancel()
	protocols := db.Collection(protocolCol)
	if slug := cCtx.String("slug"); slug != "all" {
		doc, err := protocols.Doc(slug).Get(ctx)
		if err != nil {
			return err
		}
		_, err = refreshTvl(ctx, db, doc)
		return err
	}

	docs, err := protocols.Documents(ctx).GetAll()
	if err != nil {
		return err
	}
	var failures error
	var attempted, refreshed int
	for _, doc := range docs {
		if len(doc.Data()) == 0 {
			slog.Warn("Skipping empty protocol document", "id", doc.Ref.ID)
			continue
		}
		attempted++
		updated, err := refreshTvl(ctx, db, doc)
		if err != nil {
			slog.Error("TVL refresh failed", "protocol", doc.Ref.ID, "error", err)
			failures = errors.Join(failures, fmt.Errorf("%s: %w", doc.Ref.ID, err))
			continue
		}
		if updated {
			refreshed++
		}
	}
	slog.Info("TVL refresh complete", "attempted", attempted, "refreshed", refreshed)
	if refreshed == 0 && failures == nil {
		return fmt.Errorf("no fresh TVL observations for %s", protocolCol)
	}
	if attempted == 0 {
		return fmt.Errorf("no protocol TVL records found in %s", protocolCol)
	}
	return failures
}

func refreshTvl(ctx context.Context, db *firestore.Client, doc *firestore.DocumentSnapshot) (bool, error) {
	slug, _ := doc.Data()["slug"].(string)
	if slug == "" {
		return false, fmt.Errorf("missing DeFiLlama slug")
	}
	source, _ := doc.Data()["tvl_source_slug"].(string)
	requestSlug := slug
	if source != "" {
		requestSlug = source
	}
	value, fetchErr := defiliama.GetTvl(requestSlug)
	observed := time.Now().UTC()
	updated := false
	writeErr := db.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		updated = false
		current, err := tx.Get(doc.Ref)
		if err != nil {
			return err
		}
		data := current.Data()
		currentSource, _ := data["tvl_source_slug"].(string)
		if data["slug"] != slug || currentSource != source {
			return fmt.Errorf("DeFiLlama slug changed during refresh")
		}
		var updates []firestore.Update

		stored, _ := data["tvl_updated_at"].(time.Time)
		if !observed.Before(stored) {
			tvlStatus := "observed"
			if fetchErr != nil {
				tvlStatus = "unavailable"
			} else {
				updated = true
				updates = append(updates, firestore.Update{Path: "tvl", Value: value},
					firestore.Update{Path: "tvl_updated_at", Value: observed},
					firestore.Update{Path: "tvl_observed_source_slug", Value: requestSlug})
				parent := tvlIncludedIn(requestSlug)
				if parent != "" && data["tvl_included_in"] != parent {
					updates = append(updates, firestore.Update{Path: "tvl_included_in", Value: parent})
				} else if parent == "" && data["tvl_included_in"] != nil {
					updates = append(updates, firestore.Update{Path: "tvl_included_in", Value: firestore.Delete})
				}
			}
			if data["tvl_status"] != tvlStatus {
				updates = append(updates, firestore.Update{Path: "tvl_status", Value: tvlStatus})
			}
		}
		if len(updates) == 0 {
			return nil
		}
		return tx.Update(doc.Ref, updates)
	})
	if writeErr != nil {
		return false, writeErr
	}
	if fetchErr != nil && source == "" && knownUnavailableTVL(slug, fetchErr) {
		slog.Info("Known DeFiLlama catalog gap", "slug", slug)
		return false, nil
	}
	return updated, fetchErr
}

func knownUnavailableTVL(slug string, err error) bool {
	switch slug {
	case "bondi-finance", "kleidi", "singularity":
		var httpErr defiliama.HTTPError
		return errors.As(err, &httpErr) && httpErr.Status == http.StatusBadRequest
	case "immunefi":
		return errors.Is(err, io.EOF)
	default:
		return false
	}
}
