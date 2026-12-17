package web

import (
	"context"
	"errors"
	"reflect"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Older embedded servers acknowledge abort without rolling back writes.
// Exercise the same driver session and database before touching inventory.
func (s *Server) shopTransactions(ctx context.Context) bool {
	if s.shopRollbackVerified.Load() {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	session, err := s.db.Client().StartSession()
	if err != nil {
		return false
	}
	defer session.EndSession(ctx)
	probes := s.db.Collection("shopTransactionChecks")
	filter := bson.M{"_id": randomID()}
	if _, err = probes.InsertOne(ctx, filter); err != nil {
		return false
	}
	defer probes.DeleteOne(ctx, filter)
	if session.StartTransaction() != nil {
		return false
	}
	tx := mongo.NewSessionContext(ctx, session)
	result, err := probes.DeleteOne(tx, filter)
	if err != nil || result.DeletedCount != 1 || !errors.Is(probes.FindOne(tx, filter).Err(), mongo.ErrNoDocuments) {
		return false
	}
	if session.AbortTransaction(ctx) != nil {
		return false
	}
	if probes.FindOne(ctx, filter).Err() != nil {
		return false
	}
	s.shopRollbackVerified.Store(true)
	return true
}

var errShopChanged = errors.New("shop inventory changed")

// Keep the receipt insertion and every inventory write in one transaction.
// The driver retries write conflicts with a fresh snapshot. Never reuse
// stock or field values from a previous attempt.
func (s *Server) insertShopOrder(ctx context.Context, board string, settings bson.M, lines []shopCartLine, order any, invoice bson.M) error {
	cards := s.db.Collection("cards")
	tracked := false
	for _, line := range lines {
		tracked = tracked || line.StockTracked
	}
	decrement := tracked && settings["decrementStock"] != false
	if !decrement && invoice == nil {
		_, err := cards.InsertOne(ctx, order)
		return err
	}
	if !s.shopTransactions(ctx) {
		return errShopChanged
	}
	session, err := s.db.Client().StartSession()
	if err != nil {
		return err
	}
	defer session.EndSession(ctx)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = session.WithTransaction(ctx, func(tx context.Context) (any, error) {
		var current bson.M
		if err := s.db.Collection("boards").FindOne(tx, bson.M{"_id": eq(board), "archived": bson.M{"$ne": true}, "deletedAt": nil}).Decode(&current); err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(asM(current["shopSettings"]), settings) || !shopOrderDestinationAvailable(tx, s, board, settings) {
			return nil, errShopChanged
		}
		if invoice != nil {
			if _, err := s.db.Collection("billingInvoices").InsertOne(tx, invoice); err != nil {
				return nil, err
			}
		}
		if !decrement {
			return cards.InsertOne(tx, order)
		}
		stockID := strOf(settings["stockFieldId"])
		for _, id := range []string{stockID, strOf(settings["priceFieldId"])} {
			if id == "" || s.db.Collection("customFields").FindOne(tx, bson.M{"_id": eq(id), "boardIds": eq(board), "adminOnly": bson.M{"$ne": true}}).Err() != nil {
				return nil, errShopChanged
			}
		}
		for _, line := range lines {
			filter := bson.M{"_id": eq(line.ID), "boardId": eq(board), "archived": false, "deletedAt": nil, "title": eq(line.Title), "listId": eq(line.listID)}
			var product bson.M
			if err := cards.FindOne(tx, filter).Decode(&product); err != nil {
				return nil, err
			}
			fields, ok := product["customFields"].(bson.A)
			if !ok || !reflect.DeepEqual(plain(fields), line.fields) {
				return nil, errShopChanged
			}
			if !line.StockTracked {
				continue
			}
			found := false
			for i, raw := range fields {
				field := asM(raw)
				if field["_id"] != stockID {
					continue
				}
				n, valid := shopNumber(field["value"])
				if found || !valid || line.Quantity < 1 || n < float64(line.Quantity) || n > 9007199254740991 {
					return nil, errShopChanged
				}
				field["value"] = n - float64(line.Quantity)
				fields[i] = field
				found = true
			}
			if !found {
				return nil, errShopChanged
			}
			result, err := cards.UpdateOne(tx, filter, bson.M{"$set": bson.M{"customFields": fields, "modifiedAt": time.Now().UTC()}})
			if err != nil {
				return nil, err
			}
			if result.ModifiedCount != 1 {
				return nil, errShopChanged
			}
		}
		return cards.InsertOne(tx, order)
	})
	return err
}
