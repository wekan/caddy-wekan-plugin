package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type shopCartLine struct {
	fields                      any
	listID                      string
	ID, Title, Unit, Total, SKU string
	UnitMinor, LineMinor        int64
	Quantity, Stock             int
	Unavailable, StockTracked   bool
}

func shopCartLocation(b *Board) string {
	return shopLocation(b, "", "") + "&cart=1"
}

func setShopCartCookie(w http.ResponseWriter, r *http.Request, boardID, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: shopCartCookie(boardID), Value: value, Path: "/b/" + boardID + "/",
		HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode, MaxAge: maxAge,
	})
}

func shopCartCookie(boardID string) string {
	return "weddy-shop-" + boardID
}

func readShopCart(r *http.Request, boardID string) map[string]int {
	items := map[string]int{}
	cookie, err := r.Cookie(shopCartCookie(boardID))
	if err == nil && len(cookie.Value) <= 3600 {
		if raw, err := base64.RawURLEncoding.DecodeString(cookie.Value); err == nil {
			_ = json.Unmarshal(raw, &items)
		}
	}
	clean := make(map[string]int)
	for id, qty := range items {
		if validID(id) && qty > 0 && qty <= 999 {
			clean[id] = qty
		}
	}
	return clean
}

func (s *Server) updateShopCart(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	u := s.currentUser(r)
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	if r.ParseForm() != nil {
		http.Error(w, "Invalid cart", http.StatusBadRequest)
		return
	}
	id := r.PostForm.Get("product")
	qty, err := strconv.Atoi(r.PostForm.Get("quantity"))
	if err != nil || !validID(id) || qty < 0 || qty > 999 {
		http.Error(w, "Invalid cart quantity", http.StatusBadRequest)
		return
	}
	cart := readShopCart(r, b.ID)
	if r.PostForm.Get("add") == "1" {
		qty += cart[id]
	}
	if qty > 999 {
		http.Error(w, "Invalid cart quantity", http.StatusBadRequest)
		return
	}
	if qty == 0 {
		delete(cart, id)
	} else {
		cart[id] = qty
	}
	raw, err := json.Marshal(cart)
	value := base64.RawURLEncoding.EncodeToString(raw)
	if err != nil || len(cart) > 100 || len(value) > 3600 {
		http.Error(w, "Cart is full", http.StatusBadRequest)
		return
	}
	setShopCartCookie(w, r, b.ID, value, 30*86400)
	http.Redirect(w, r, shopCartLocation(b), http.StatusSeeOther)
}

func shopCartQuote(products []shopProduct, quantities map[string]int, currency string) ([]shopCartLine, int64, int) {
	byID := make(map[string]shopProduct, len(products))
	for _, product := range products {
		byID[product.ID] = product
	}
	ids := make([]string, 0, len(quantities))
	for id := range quantities {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	lines := make([]shopCartLine, 0, len(ids))
	var sum int64
	digits := 0
	for _, id := range ids {
		qty := quantities[id]
		product, live := byID[id]
		line := shopCartLine{ID: id, fields: product.fields, listID: product.ListID, Quantity: qty, Stock: product.Stock,
			Unavailable: !live || qty > product.Stock, StockTracked: product.StockTracked, Title: product.Title, Unit: product.Price, SKU: product.SKU}
		if live {
			if qty < 1 || product.Minor > (9007199254740991-sum)/int64(qty) {
				line.Unavailable = true
			}
			digits = product.Digits
			if !line.Unavailable {
				total := int64(qty) * product.Minor
				line.Total = shopMoney(total, digits, currency)
				line.UnitMinor, line.LineMinor = product.Minor, total
				sum += total
			}
		}
		lines = append(lines, line)
	}
	return lines, sum, digits
}

func shopTaxTotals(sum int64, rate int64, included bool) (net, vat, total int64) {
	denominator := int64(10000)
	if included {
		denominator += rate
	}
	// Split the product so even the largest supported catalog total fits.
	vat = (sum/denominator)*rate + ((sum%denominator)*rate+denominator/2)/denominator
	if included {
		return sum - vat, vat, sum
	}
	return sum, vat, sum + vat
}

func shopOrderDestinationAvailable(ctx context.Context, s *Server, sourceBoard string, settings bson.M) bool {
	boardID, listID := strOf(settings["ordersBoardId"]), strOf(settings["ordersListId"])
	if boardID == "" {
		boardID = sourceBoard
	}
	if !validID(boardID) || !validID(listID) {
		return false
	}
	if err := s.db.Collection("boards").FindOne(ctx, bson.M{
		"_id": eq(boardID), "permission": "private", "archived": bson.M{"$ne": true}, "deletedAt": nil,
	}).Err(); err != nil {
		return false
	}
	return s.db.Collection("lists").FindOne(ctx, bson.M{
		"_id": eq(listID), "boardId": eq(boardID), "archived": bson.M{"$ne": true}, "deletedAt": nil,
	}).Err() == nil
}

func (s *Server) shopUsesPrivateDestination(ctx context.Context, boardID string) (bool, error) {
	configured := bson.M{"$exists": true, "$nin": bson.A{nil, ""}}
	err := s.db.Collection("boards").FindOne(ctx, bson.M{
		"archived": bson.M{"$ne": true}, "deletedAt": nil, "shopSettings.enabled": true,
		"shopSettings.ordersListId": configured,
		"$or": bson.A{
			bson.M{"shopSettings.ordersBoardId": eq(boardID)},
			bson.M{"_id": eq(boardID), "shopSettings.ordersBoardId": bson.M{"$in": bson.A{nil, ""}}},
		},
	}).Err()
	if err == mongo.ErrNoDocuments {
		return false, nil
	}
	return err == nil, err
}
