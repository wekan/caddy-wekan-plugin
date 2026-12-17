package web

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func billingContains(raw any, key string) bool {
	values, _ := raw.(bson.A)
	for _, value := range values {
		if value == key {
			return true
		}
	}
	return false
}

// Explicit profile, first matching team, then first matching organization.
// A profile restriction applies even to feature previewers.
func shopBillingEnabled(setting, user bson.M) bool {
	profiles, _ := setting["featureProfiles"].(bson.A)
	var selected bson.M
	for _, field := range []string{"featureProfileId", "teamId", "orgId"} {
		for _, entry := range profiles {
			profile := asM(entry)
			id, ok := profile["_id"].(string)
			if !ok {
				continue
			}
			if field == "featureProfileId" {
				if id != "" && user[field] == id {
					selected = profile
				}
			} else {
				key := "teams"
				if field == "orgId" {
					key = "orgs"
				}
				groups, _ := user[key].(bson.A)
				for _, group := range groups {
					value, _ := asM(group)[field].(string)
					if value != "" && billingContains(profile[field+"s"], value) {
						selected = profile
						break
					}
				}
			}
			if selected != nil {
				break
			}
		}
		if selected != nil {
			break
		}
	}
	if billingContains(selected["hidden"], "billing") {
		return false
	}
	if user["featurePreview"] == true || (user["isAdmin"] == true && setting["featurePreviewAdmins"] == true) {
		return true
	}
	if state, ok := asM(setting["featureStates"])["billing"].(bool); ok {
		return state
	}
	return setting["featureApprovalRequired"] != true || billingContains(setting["featureKnownKeys"], "billing")
}

func (s *Server) shopInvoice(ctx context.Context, board, destination, owner, id, name string, record shopOrderRecord) (bson.M, error) {
	if owner == "" {
		return nil, nil
	}
	for _, bid := range []string{board, destination} {
		var b bson.M
		if err := s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(bid)}).Decode(&b); err != nil {
			return nil, err
		}
		members, _ := b["members"].(bson.A)
		active := false
		for _, raw := range members {
			m := asM(raw)
			if m["userId"] == owner && m["isAdmin"] == true && m["isActive"] != false {
				active = true
				break
			}
		}
		if !active {
			return nil, errShopChanged
		}
		if board == destination {
			break
		}
	}
	var user, setting, stored bson.M
	if err := s.db.Collection("users").FindOne(ctx, bson.M{"_id": eq(owner)}).Decode(&user); err != nil {
		return nil, err
	}
	if err := s.db.Collection("settings").FindOne(ctx, bson.M{}).Decode(&setting); err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}
	if !shopBillingEnabled(setting, user) {
		return nil, nil
	}
	if err := s.db.Collection("billingProfiles").FindOne(ctx, bson.M{"boardId": eq(board)}).Decode(&stored); err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}
	profile := asM(stored["profile"])
	if len(profile) == 0 {
		profile = bson.M{"paymentTermsDays": 14, "referenceType": "rf", "paymentMethods": bson.A{}, "billTime": true, "quoteValidDays": 30}
	}
	days := 14
	if value, ok := shopNumber(profile["paymentTermsDays"]); ok && value >= 0 && value <= 365 {
		days = int(value)
	}
	now := time.Now().UTC()
	invoices := s.db.Collection("billingInvoices")
	count, err := invoices.CountDocuments(ctx, bson.M{"number": bson.M{"$regex": fmt.Sprintf("^(INV|CRN)-%d-", now.Year())}})
	if err != nil {
		return nil, err
	}
	// Use the number as the primary key so concurrent Shop checkouts cannot reuse it.
	for attempt := 1; attempt <= 5; attempt++ {
		number := fmt.Sprintf("INV-%d-%04d", now.Year(), count+int64(attempt))
		err := invoices.FindOne(ctx, bson.M{"number": number}).Err()
		if err == nil {
			continue
		}
		if !errors.Is(err, mongo.ErrNoDocuments) {
			return nil, err
		}
		doc := bson.M{"_id": number, "number": number, "boardId": board, "createdBy": owner, "kind": "invoice", "status": "sent", "customer": name,
			"reference": id, "notes": id, "issuer": profile, "currency": record.Currency, "netMinor": record.NetMinor, "vatPercent": record.VATPercent,
			"vatMinor": record.VATMinor, "totalMinor": record.TotalMinor, "lines": record.InvoiceLines, "payments": bson.A{}, "totalHours": 0,
			"createdAt": now, "modifiedAt": now, "statusChangedAt": now, "issueDate": now.Format("2006-01-02"), "dueDate": now.AddDate(0, 0, days).Format("2006-01-02")}
		if record.Billing.Reference != "" {
			doc["paymentReference"] = record.Billing.Reference
		}
		return doc, nil
	}
	return nil, errShopChanged
}
