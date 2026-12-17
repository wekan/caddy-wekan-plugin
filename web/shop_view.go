package web

import (
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var shopDecimal = regexp.MustCompile(`^[0-9]{1,10}([.,][0-9]{1,8})?$`)
var shopCurrency = regexp.MustCompile(`^[A-Z]{3}$`)

type shopProduct struct {
	fields any
	Card
	Price, SKU, URL, Image string
	SoldOut                bool
	Stock                  int
	StockTracked           bool
	Minor                  int64
	Digits                 int
	listSort               float64
}

func shopLocation(b *Board, category, product string) string {
	params := url.Values{"view": {"shop"}}
	if category != "" {
		params.Set("category", category)
	}
	if product != "" {
		params.Set("product", product)
	}
	return "/b/" + b.ID + "/" + b.Slug + "?" + params.Encode()
}

func shopNumber(value any) (float64, bool) {
	n, ok := toFloat(value)
	if text, isText := value.(string); isText {
		text = strings.TrimSpace(text)
		if !shopDecimal.MatchString(text) {
			return 0, false
		}
		var err error
		n, err = strconv.ParseFloat(strings.ReplaceAll(text, ",", "."), 64)
		ok = err == nil
	}
	return n, ok && !math.IsNaN(n) && !math.IsInf(n, 0)
}

func shopMinor(value any, currency string) (int64, int, bool) {
	price, ok := shopNumber(value)
	if !ok || price < 0 || price > 1e9 {
		return 0, 0, false
	}
	digits := 2
	switch currency {
	case "BIF", "CLP", "DJF", "GNF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "UYI", "VND", "VUV", "XAF", "XOF", "XPF":
		digits = 0
	case "BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND":
		digits = 3
	case "CLF", "UYW":
		digits = 4
	case "BTC", "LTC", "ETH":
		digits = 8
	}
	factor := math.Pow10(digits)
	minor := math.Round(price * factor)
	if minor > 9007199254740991 {
		return 0, 0, false
	}
	return int64(minor), digits, true
}

func shopMoney(minor int64, digits int, currency string) string {
	amount := strconv.FormatInt(minor, 10)
	if digits > 0 {
		if padding := digits + 1 - len(amount); padding > 0 {
			amount = strings.Repeat("0", padding) + amount
		}
		at := len(amount) - digits
		amount = amount[:at] + "." + amount[at:]
	}
	return amount + " " + currency
}

func shopPrice(value any, currency string) string {
	minor, digits, ok := shopMinor(value, currency)
	if !ok {
		return ""
	}
	return shopMoney(minor, digits, currency)
}

func shopVATRate(settings bson.M) int64 {
	rate, ok := shopNumber(settings["vatPercent"])
	if !ok || rate < 0 || rate > 100 {
		return 0
	}
	return int64(math.Round(rate * 100))
}

func (s *Server) boardShop(w http.ResponseWriter, r *http.Request, b *Board, u *User, lanes []lane) {
	ctx := r.Context()
	lang := languageOf(r, u).Tag
	var raw bson.M
	_ = s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(b.ID)},
		options.FindOne().SetProjection(bson.M{"shopSettings": 1})).Decode(&raw)
	settings := asM(raw["shopSettings"])
	title := strOf(settings["title"])
	if title == "" {
		title = b.Title
	}
	data := map[string]any{"Title": title, "Board": b, "User": u, "Home": shopLocation(b, "", ""),
		"Views": s.boardViewEntries(r, b, u, lang, "shop"), "Enabled": settings["enabled"] == true}
	if u != nil && (u.IsAdmin || b.AdminOf(u.ID)) {
		data["SettingsURL"] = "/b/" + b.ID + "/" + b.Slug + "/shop/settings"
	}
	if settings["enabled"] != true {
		if r.Method == http.MethodPost {
			http.Error(w, "Order unavailable", http.StatusConflict)
			return
		}
		s.render(w, r, "shop", http.StatusOK, data)
		return
	}
	policy := s.textPolicy(ctx)
	data["Intro"] = viewer(strOf(settings["intro"]), policy)
	currency := strings.ToUpper(strOf(settings["currency"]))
	if !shopCurrency.MatchString(currency) {
		currency = "EUR"
	}
	allowedFields := make(map[string]bool)
	for _, def := range s.findDocs(ctx, "customFields", bson.M{"boardIds": eq(b.ID)}) {
		if def["adminOnly"] != true {
			allowedFields[strOf(def["_id"])] = true
		}
	}
	priceID, skuID, stockID := strOf(settings["priceFieldId"]), strOf(settings["skuFieldId"]), strOf(settings["stockFieldId"])
	if !allowedFields[priceID] {
		if r.Method == http.MethodPost {
			http.Error(w, "Order unavailable", http.StatusConflict)
			return
		}
		s.render(w, r, "shop", http.StatusOK, data)
		return
	}
	rawCards := make(map[string]map[string]any)
	for _, doc := range s.findDocs(ctx, "cards", bson.M{"boardId": eq(b.ID), "archived": false, "deletedAt": nil},
		options.Find().SetProjection(bson.M{"customFields": 1})) {
		rawCards[strOf(doc["_id"])] = doc
	}
	saleLists := stringsOf(settings["saleListIds"])
	orders := strOf(settings["ordersListId"])
	category := r.URL.Query().Get("category")
	var products []shopProduct
	usedLabels := make(map[string]bool)
	for _, lane := range lanes {
		for _, list := range lane.Lists {
			if list.ID == orders || (len(saleLists) > 0 && !slices.Contains(saleLists, list.ID)) {
				continue
			}
			for _, card := range list.Cards {
				if (card.Type != "" && card.Type != "cardType-card") ||
					(u != nil && assignedOnlyOn(b, u) && !slices.Contains(card.Assignees, u.ID)) {
					continue
				}
				fields := make(map[string]any)
				for _, field := range fieldValues(rawCards[card.ID]) {
					id := strOf(field["_id"])
					if allowedFields[id] {
						fields[id] = field["value"]
					}
				}
				minor, digits, ok := shopMinor(fields[priceID], currency)
				if !ok {
					continue
				}
				stock, tracked := shopNumber(fields[stockID])
				sku := jsSlice16(strOf(fields[skuID]), 100)
				if n, ok := toFloat(fields[skuID]); ok {
					sku = strconv.FormatFloat(n, 'f', -1, 64)
				}
				available := 999
				if tracked {
					available = int(max(0, min(999, math.Floor(stock))))
				}
				products = append(products, shopProduct{Card: card, fields: rawCards[card.ID]["customFields"], Price: shopMoney(minor, digits, currency), SKU: sku,
					Minor: minor, Digits: digits, Stock: available, StockTracked: tracked, SoldOut: available == 0, listSort: list.Sort})
				for _, id := range card.LabelIDs {
					usedLabels[id] = true
				}
			}
		}
	}
	data["CartURL"] = shopCartLocation(b)
	data["CartAction"] = "/b/" + b.ID + "/" + b.Slug + "/shop/cart"
	checkout := r.Method == http.MethodPost || r.URL.Query().Get("checkout") == "1"
	if checkout || r.URL.Query().Get("cart") == "1" {
		w.Header().Set("Cache-Control", "private, no-store")
		data["Cart"], data["CartLines"], data["CartTotal"] = true, nil, ""
		lines, sum, digits := shopCartQuote(products, readShopCart(r, b.ID), currency)
		rate := shopVATRate(settings)
		// Match billing invoices: keep catalog prices, apply a zero VAT rate.
		reverseCharge := settings["reverseCharge"] == true
		if reverseCharge {
			rate = 0
		}
		data["ReverseCharge"] = reverseCharge
		net, vat, total := shopTaxTotals(sum, rate, settings["pricesIncludeVat"] != false)
		receipt := shopReceipt{ReverseCharge: reverseCharge, Total: shopMoney(total, digits, currency)}
		if settings["paymentTermsDays"] != nil || settings["penaltyInterestPercent"] != nil {
			if terms, ok := shopTerms(settings["paymentTermsDays"], settings["penaltyInterestPercent"]); ok {
				receipt.Terms = &terms
			}
		}
		receipt.IssuerContact = map[string]string{}
		for _, field := range issuerContactFields {
			if value, valid := issuerContactValue(field.Key, strOf(settings[field.Key]), field.Limit); valid && value != "" {
				receipt.IssuerContact[field.Key] = value
			}
		}
		receipt.Issuer, _ = shopContactField(strOf(settings["billingIssuerName"]), 200, false)
		receipt.IssuerBusinessID, _ = shopContactField(strOf(settings["billingIssuerBusinessID"]), 50, false)
		receipt.IssuerVATID, _ = shopContactField(strOf(settings["billingIssuerVATID"]), 100, false)
		receipt.IssuerAddress, _ = shopContactField(strOf(settings["billingIssuerAddress"]), 500, true)
		receipt.Footer, _ = shopContactField(strOf(settings["billingFooter"]), 1000, true)
		data["CartLines"], data["CartTotal"] = lines, receipt.Total
		if rate > 0 || reverseCharge {
			receipt.Net, receipt.VAT = shopMoney(net, digits, currency), shopMoney(vat, digits, currency)
			data["TaxNet"], data["TaxVAT"] = receipt.Net, receipt.VAT
		}
		canReview := len(lines) > 0 && total <= 9007199254740991 && shopOrderDestinationAvailable(r.Context(), s, b.ID, settings)
		requiresStockUpdate := false
		for _, line := range lines {
			requiresStockUpdate = requiresStockUpdate || line.StockTracked
			if line.Unavailable {
				canReview = false
			}
		}
		mayOrder := canReview && (u != nil || settings["guestCheckout"] == true) && (!requiresStockUpdate || settings["decrementStock"] == false || (checkout && s.shopTransactions(ctx)))
		quote := shopOrderQuote(b.ID, lines, total, currency, settings)
		if r.Method == http.MethodPost {
			if !mayOrder {
				http.Error(w, "Order unavailable", http.StatusConflict)
				return
			}
			s.saveShopOrder(w, r, b, u, settings, lines, receipt, shopOrderRecord{VATPercent: float64(rate) / 100, Currency: currency, NetMinor: net, VATMinor: vat, TotalMinor: total}, quote)
			return
		}
		if canReview {
			if u == nil && settings["guestCheckout"] != true {
				data["CheckoutLogin"] = true
			} else {
				data["CheckoutURL"] = shopLocation(b, "", "") + "&checkout=1"
				if checkout {
					data["CheckoutReview"] = true
					data["Terms"] = receipt.Terms
					data["IssuerContact"] = receipt.IssuerContact
					data["IssuerBusinessID"] = receipt.IssuerBusinessID
					data["Issuer"], data["IssuerVATID"], data["IssuerAddress"] = receipt.Issuer, receipt.IssuerVATID, receipt.IssuerAddress
					data["Instructions"] = shopManualInstructions(settings, lang, currency)
					data["Footer"] = receipt.Footer
					amount, paymentCurrency, _ := strings.Cut(receipt.Total, " ")
					methods := shopPaymentMethods(settings)
					_, link := shopMethod(methods, "link")
					if shopPaymentURL(strOf(link["url"]), amount, paymentCurrency, "preview", "preview") != "" {
						label := strOf(link["label"])
						if label == "" {
							label = tr(lang, msg("billing-method-link"))
						}
						data["OnlinePaymentLabel"] = label
					}
					_, paypal := shopMethod(methods, "paypal")
					data["OffersPayPal"] = shopPayPalURL(strOf(paypal["user"]), amount, paymentCurrency) != ""
					if mayOrder {
						data["OrderAction"] = "/b/" + b.ID + "/" + b.Slug + "/shop/order"
						data["OrderID"], data["Quote"] = randomID(), quote
					}
					data["TermsURL"] = shopTermsURL(strOf(settings["termsUrl"]))
				}
			}
		}
		s.render(w, r, "shop", http.StatusOK, data)
		return
	}
	sort.SliceStable(products, func(i, j int) bool {
		a, b := products[i], products[j]
		if a.listSort != b.listSort {
			return a.listSort < b.listSort
		}
		if a.Sort != b.Sort {
			return a.Sort < b.Sort
		}
		return a.Title < b.Title
	})
	var categories []map[string]string
	ticked := stringsOf(settings["categoryLabelIds"])
	validCategory := category == ""
	for _, label := range b.Labels {
		if usedLabels[label.ID] && (len(ticked) == 0 || slices.Contains(ticked, label.ID)) {
			name := label.Name
			if name == "" {
				name = label.Color
			}
			categories = append(categories, map[string]string{"Name": name, "URL": shopLocation(b, label.ID, "")})
			validCategory = validCategory || category == label.ID
		}
	}
	if !validCategory {
		category = ""
	}
	pick := r.URL.Query().Get("product")
	var visible []shopProduct
	for _, product := range products {
		if category != "" && !slices.Contains(product.LabelIDs, category) {
			continue
		}
		product.URL = shopLocation(b, category, product.ID)
		for _, attachment := range s.cardAttachments(r, b, product.ID) {
			if attachment.IsImage && strings.HasPrefix(attachment.Type, "image/") && inline[attachment.Type] {
				if product.Image == "" || attachment.ID == product.CoverID {
					product.Image = attachmentURL(attachment.ID)
				}
			}
		}
		visible = append(visible, product)
		if pick == product.ID {
			data["Product"] = product
			data["Description"] = viewer(product.Description, policy)
		}
	}
	data["Categories"], data["Products"] = categories, visible
	s.render(w, r, "shop", http.StatusOK, data)
}
