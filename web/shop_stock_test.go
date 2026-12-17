package web

import (
	"context"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestShopTransactions(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	supported := w.s.shopTransactions(ctx)
	board, list, stock, price := randomID(), randomID(), randomID(), randomID()
	settings := bson.M{"stockFieldId": stock, "priceFieldId": price, "ordersListId": list, "enabled": true}
	insert := func(collection string, doc bson.M) {
		t.Helper()
		if _, err := w.db.Collection(collection).InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	insert("boards", bson.M{"_id": board, "permission": "private", "shopSettings": settings})
	insert("lists", bson.M{"_id": list, "boardId": board})
	for _, id := range []string{stock, price} {
		insert("customFields", bson.M{"_id": id, "boardIds": bson.A{board}})
	}
	var lines []shopCartLine
	for _, quantity := range []int{2, 1} {
		id := randomID()
		fields := bson.A{bson.M{"_id": stock, "value": int32(quantity)}, bson.M{"_id": price, "value": int32(12)}}
		insert("cards", bson.M{"_id": id, "boardId": board, "listId": "sale", "title": "shirt", "archived": false, "customFields": fields})
		lines = append(lines, shopCartLine{ID: id, listID: "sale", Title: "shirt", Quantity: quantity, StockTracked: true, fields: plain(fields)})
	}
	order := func(id string) error {
		return w.s.insertShopOrder(ctx, board, settings, lines, bson.M{"_id": id, "boardId": board, "listId": list}, nil)
	}
	check := func(count int64) {
		t.Helper()
		n, err := w.db.Collection("cards").CountDocuments(ctx, bson.M{"listId": list})
		if err != nil || n != count {
			t.Fatalf("orders: %d %v", n, err)
		}
		for _, line := range lines {
			fields := fieldValues(w.s.findDoc(ctx, "cards", bson.M{"_id": line.ID}))
			n, ok := shopNumber(fields[0]["value"])
			if !ok || n != float64(line.Quantity)*(1-float64(count)) {
				t.Fatalf("stock: %v", fields)
			}
		}
	}
	if !supported {
		if err := order(randomID()); err != errShopChanged {
			t.Fatalf("unsupported backend must reject tracked orders: %v", err)
		}
		check(0)
		t.Log("verified fallback without rollback")
		return
	}
	t.Log("verified rollback support")
	// The duplicate order ID fails only after both inventory updates.
	if err := order(lines[0].ID); !mongo.IsDuplicateKeyError(err) {
		t.Fatalf("duplicate: %v", err)
	}
	check(0)
	start := make(chan struct{})
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { <-start; results <- order(randomID()) }()
	}
	close(start)
	a, b := <-results, <-results
	if (a == nil) == (b == nil) {
		t.Fatalf("expected one winner: %v / %v", a, b)
	}
	check(1)
}
