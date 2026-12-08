package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"SHDB/pkg/types"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func matchesRegistration(data map[string]any, event registration) bool {
	if data["registryChainId"] != int64(event.Registry.Chain) {
		return false
	}
	hash, _ := data["registryTransaction"].(string)
	address, _ := data["agreementAddress"].(string)
	index, hasIndex := data["registryLogIndex"].(int64)
	registry, hasRegistry := data["registryAddress"].(string)
	adopter, hasAdopter := data["registryAdopter"].(string)
	if !strings.EqualFold(address, event.Agreement.Hex()) || hasAdopter && !strings.EqualFold(adopter, event.Adopter.Hex()) {
		return false
	}
	if strings.EqualFold(hash, event.Log.TxHash.Hex()) {
		return (!hasIndex || index == int64(event.Log.Index)) && (!hasRegistry || strings.EqualFold(registry, event.Registry.Address))
	}
	origin, ok := migrationOrigin(event)
	return ok && strings.EqualFold(hash, origin.Transaction) && (!hasIndex || index == int64(origin.LogIndex)) &&
		(!hasRegistry || strings.EqualFold(registry, origin.Registry))
}

func migrationOrigin(event registration) (migrationPredecessor, bool) {
	origin, ok := migrationPredecessors[event.ID()]
	return origin, ok && event.Migration && strings.EqualFold(event.MigrationSource.Hex(), origin.Source)
}

func fieldString(data map[string]any, field string) string {
	value, _ := data[field].(string)
	return value
}

func existingAgreement(tx *firestore.Transaction, agreements *firestore.CollectionRef, prior *firestore.DocumentSnapshot, event registration) (*firestore.DocumentSnapshot, error) {
	if matchesRegistration(documentData(prior), event) {
		return prior, nil
	}
	docs, err := tx.Documents(agreements.Where("registryChainId", "==", event.Registry.Chain)).GetAll()
	if err != nil {
		return nil, err
	}
	var match *firestore.DocumentSnapshot
	for _, doc := range docs {
		if !matchesRegistration(doc.Data(), event) {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("multiple documents match %s; resolve the listing reference before importing", event.ID())
		}
		match = doc
	}
	return match, nil
}

func publishRegistration(ctx context.Context, db *firestore.Client, event registration, agreementCol, protocolPath, eventPath string, protocolFields, agreementFields map[string]any, force bool, approvedTerms string, tvlErr error) error {
	protocol := db.Doc(protocolPath)
	entity := db.Doc(adopterPath(agreementCol, event))
	index := db.Collection(agreementCol + "_registrations")
	queue := index.Doc(event.ID())
	return db.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		docs, err := tx.GetAll([]*firestore.DocumentRef{protocol, entity, queue})
		if err != nil {
			return err
		}
		listing, entityDoc, indexed := docs[0], docs[1], docs[2]
		if listing.Exists() && !force {
			return fmt.Errorf("protocol already exists; use --force to update it")
		}
		var prior *firestore.DocumentSnapshot
		if ref, ok := listing.Data()["safeHarborAgreement"].(*firestore.DocumentRef); ok {
			prior, err = tx.Get(ref)
			if err != nil && status.Code(err) != codes.NotFound {
				return err
			}
		}

		existing, err := existingAgreement(tx, db.Collection(agreementCol), prior, event)
		if err != nil {
			return err
		}
		agreement := db.Doc(eventPath)
		if existing != nil {
			agreement = existing.Ref
		}
		first := firstRegistrationDate(event, docDate(entityDoc), docDate(indexed))
		if first.IsZero() {
			return fmt.Errorf("migration date is unresolved; index its earlier verified registration before publishing")
		}

		proto := resolveReferences(db, protocolFields)
		proto["safeHarborAgreement"] = agreement
		record := resolveReferences(db, agreementFields)
		if listing.Exists() {
			for _, field := range []string{"name", "website", "icon", "category", "contactDetails", "tvl", "tvl_updated_at", "tvl_status", "tvl_included_in", "tvl_observed_source_slug"} {
				delete(proto, field)
			}
		} else if _, ok := proto["tvl"]; !ok {
			if tvlErr != nil {
				return fmt.Errorf("new listing requires a DeFiLlama TVL observation: %w", tvlErr)
			}
			return fmt.Errorf("listing changed during import; rerun to obtain a TVL observation")
		}
		if existing != nil {
			for _, field := range []string{"protocol", "slug", "version", "createdAt", "createdBlock", "scopeActivationBlock"} {
				delete(record, field)
			}
			if record["adoptionProposalURI"] == "" {
				delete(record, "adoptionProposalURI")
			}
			if err := reconcileTerms(existing.Ref.Path, existing.Data(), record, agreementFields["version"].(types.SafeHarborVersion), approvedTerms); err != nil {
				return err
			}
		} else if approvedTerms != "" {
			return fmt.Errorf("terms approval requires an existing matching agreement")
		}

		if err := checkEarlierDate(existing, first); err != nil {
			return err
		}
		if documentData(listing)["adoptionEntity"] == event.entityKey() || matchesRegistration(documentData(prior), event) {
			if err := checkEarlierDate(listing, first); err != nil {
				return err
			}
		}
		proto["adoptionEntity"], proto["original_adoption_date"], record["original_adoption_date"] = event.entityKey(), first, first
		var siblings []*firestore.DocumentSnapshot
		if existing != nil {
			siblings, err = tx.Documents(protocol.Parent.Where("safeHarborAgreement", "==", agreement)).GetAll()
			if err != nil {
				return err
			}
			for _, sibling := range siblings {
				if err := checkEarlierDate(sibling, first); err != nil {
					return err
				}
			}
		}
		if priorDate := docDate(entityDoc); priorDate.IsZero() || first.Before(priorDate) {
			if err := updateEntityDate(tx, db, index, entity, event, first, listing.Ref, agreement); err != nil {
				return err
			}
		}
		for _, sibling := range siblings {
			if sibling.Ref.Path != protocol.Path && sibling.Data()["adoptionEntity"] != event.entityKey() {
				if err := tx.Update(sibling.Ref, []firestore.Update{
					{Path: "adoptionEntity", Value: event.entityKey()},
					{Path: "original_adoption_date", Value: first},
				}); err != nil {
					return err
				}
			}
		}
		if err := tx.Set(protocol, proto, firestore.MergeAll); err != nil {
			return err
		}
		if err := tx.Set(agreement, record, firestore.MergeAll); err != nil {
			return err
		}
		return tx.Set(queue, publicationFields(event, first), firestore.MergeAll)
	})
}

func updateEntityDate(tx *firestore.Transaction, db *firestore.Client, index *firestore.CollectionRef, entity *firestore.DocumentRef, event registration, first time.Time, excludedListing, excludedAgreement *firestore.DocumentRef) error {
	agreementCol := strings.TrimSuffix(index.ID, "_registrations")
	protocolCol := strings.TrimSuffix(agreementCol, AgreementCollectionName) + ProtocolCollectionName
	var affected []*firestore.DocumentSnapshot
	for _, collection := range []*firestore.CollectionRef{index, db.Collection(agreementCol), db.Collection(protocolCol)} {
		docs, err := tx.Documents(collection.Where("adoptionEntity", "==", event.entityKey())).GetAll()
		if err != nil {
			return err
		}
		if collection.ID == agreementCol {
			for _, agreement := range docs {
				linked, err := tx.Documents(db.Collection(protocolCol).Where("safeHarborAgreement", "==", agreement.Ref)).GetAll()
				if err != nil {
					return err
				}
				for _, listing := range linked {
					if listing.Data()["adoptionEntity"] == nil {
						docs = append(docs, listing)
					}
				}
			}
		}
		for _, doc := range docs {
			if doc.Ref.Path == index.Doc(event.ID()).Path || excludedListing != nil && doc.Ref.Path == excludedListing.Path ||
				excludedAgreement != nil && doc.Ref.Path == excludedAgreement.Path {
				continue
			}
			if date := docDate(doc); date.IsZero() || first.Before(date) {
				affected = append(affected, doc)
			}
		}
	}
	for _, doc := range affected {
		updates := []firestore.Update{{Path: "original_adoption_date", Value: first}}
		if doc.Ref.Parent.ID == protocolCol && doc.Data()["adoptionEntity"] == nil {
			updates = append(updates, firestore.Update{Path: "adoptionEntity", Value: event.entityKey()})
		}
		if doc.Ref.Parent.Path == index.Path {
			updates = append(updates, firestore.Update{Path: "originalDateUnresolved", Value: false})
			if doc.Data()["notificationState"] == "needs_date_review" {
				updates = append(updates, firestore.Update{Path: "notificationState", Value: "pending"})
			}
		}
		if err := tx.Update(doc.Ref, updates); err != nil {
			return err
		}
	}
	return tx.Set(entity, map[string]any{"original_adoption_date": first}, firestore.MergeAll)
}

func checkEarlierDate(doc *firestore.DocumentSnapshot, verified time.Time) error {
	if date := docDate(doc); !date.IsZero() && date.Before(verified) {
		return fmt.Errorf("%s has earlier stored date %s; review it against verified date %s", doc.Ref.Path, date.Format(time.DateOnly), verified.Format(time.DateOnly))
	}
	return nil
}

func reconcileTerms(path string, existing, record map[string]any, schema types.SafeHarborVersion, approval string) error {
	old, _ := existing["agreementDetails"].(map[string]any)
	fresh, _ := record["agreementDetails"].(map[string]any)
	if existing["version"] != string(schema) || old == nil || fresh == nil {
		return fmt.Errorf("%s: agreement schema differs; review the stored agreement", path)
	}
	shapes := []map[string]any{old, fresh}
	projected := make([]map[string]any, len(shapes))
	accountSets := make([]map[string]map[string]any, len(shapes))
	for i, shape := range shapes {
		projected[i], accountSets[i] = projectTerms(shape)
	}
	change := make(map[string]any)
	for key, current := range projected[1] {
		before, _ := json.Marshal(projected[0][key])
		after, _ := json.Marshal(current)
		if string(before) != string(after) {
			change[key] = map[string]any{"before": projected[0][key], "after": current}
		}
	}
	if len(change) == 0 {
		if approval != "" {
			return fmt.Errorf("%s: the approved terms change no longer matches the stored terms", path)
		}
		for _, field := range []string{"agreementDetails", "termsObservedBlock", "termsObservedBlockHash"} {
			delete(record, field)
		}
		return nil
	}
	diff, err := json.Marshal(change)
	if err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(append([]byte(path+"\n"), diff...)))
	if approval != digest {
		return fmt.Errorf("%s: terms drift; review the following change and pass --approve-terms=%s to apply it: %s", path, digest, diff)
	}
	stored, _ := existing["termsObservedBlock"].(int64)
	observed, _ := record["termsObservedBlock"].(int64)
	if stored > observed {
		return fmt.Errorf("%s: stored terms were observed at a newer block", path)
	}
	for key, account := range accountSets[1] {
		prior, ok := accountSets[0][key]
		if !ok {
			continue
		}
		name := fieldString(prior, "name")
		if name != "" {
			account["name"] = name
		}
		if children, ok := prior["children"]; ok && fieldString(prior, "childContractScope") == fieldString(account, "childContractScope") {
			account["children"] = children
		}
	}
	return nil
}

func projectTerms(details map[string]any) (map[string]any, map[string]map[string]any) {
	fields := make(map[string]any)
	for _, key := range []string{"name", "contact", "agreementURI", "bountyTerms"} {
		fields[key] = details[key]
	}
	accountData := make(map[string]map[string]any)
	chainData := make(map[string]any)
	chains, _ := details["chains"].([]any)
	for _, item := range chains {
		chain, _ := item.(map[string]any)
		id := fieldString(chain, "caip2ChainId")
		if id == "" {
			id = fmt.Sprintf("eip155:%v", chain["id"])
		}
		var accounts []string
		entries, _ := chain["accounts"].([]any)
		for _, entry := range entries {
			account, _ := entry.(map[string]any)
			address := fieldString(account, "address")
			if strings.HasPrefix(id, "eip155:") {
				address = strings.ToLower(address)
			}
			accountData[id+"/"+address] = account
			signature := fieldString(account, "signature")
			accounts = append(accounts, fmt.Sprintf("%s %v %s", address, account["childContractScope"], signature))
		}
		slices.Sort(accounts)
		recovery := fieldString(chain, "assetRecoveryAddress")
		if strings.HasPrefix(id, "eip155:") {
			recovery = strings.ToLower(recovery)
		}
		chainData[id] = map[string]any{"recoveryAddress": recovery, "accounts": accounts}
	}
	fields["chains"] = chainData
	return fields, accountData
}
