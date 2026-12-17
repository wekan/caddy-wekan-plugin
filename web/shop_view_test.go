package web

import (
	"context"
	"encoding/base64"
	"image/png"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestShopPrice(t *testing.T) {
	for _, test := range []struct {
		value          any
		currency, want string
	}{
		{"12,50", "EUR", "12.50 EUR"}, {12.8, "JPY", "13 JPY"},
		{"1.2345", "KWD", "1.235 KWD"}, {0.0, "EUR", "0.00 EUR"},
		{"1e4", "EUR", ""}, {-1, "EUR", ""},
	} {
		if got := shopPrice(test.value, test.currency); got != test.want {
			t.Errorf("shopPrice(%v, %s) = %q, want %q", test.value, test.currency, got, test.want)
		}
	}
}

func TestShopTaxTotals(t *testing.T) {
	net, vat, total := shopTaxTotals(1000, 2550, false)
	if net != 1000 || vat != 255 || total != 1255 {
		t.Fatalf("tax-exclusive total: %d %d %d", net, vat, total)
	}
	net, vat, total = shopTaxTotals(1255, 2550, true)
	if net != 1000 || vat != 255 || total != 1255 {
		t.Fatalf("tax-inclusive total: %d %d %d", net, vat, total)
	}
	_, vat, total = shopTaxTotals(2, 2500, false)
	if vat != 1 || total != 3 {
		t.Fatalf("minor-unit rounding: %d %d", vat, total)
	}
}

func TestShopPaymentURL(t *testing.T) {
	if got := shopPaymentURL("https://pay.example.test/invoice?a={amount}&c={currency}&n={number}", "1.25", "EUR", "x&y"); got !=
		"https://pay.example.test/invoice?a=1.25&c=EUR&n=x%26y" {
		t.Fatalf("payment link expansion: %q", got)
	}
	for _, link := range []string{"http://example.test/", "https://unsafe@example.test/", "https://{number}.example.test/", "https://{amount}/", "https://", "https://example.test/\""} {
		if got := shopPaymentURL(link, "1", "EUR", "order"); got != "" {
			t.Errorf("invalid payment link accepted: %q", got)
		}
	}
}

func TestShopQuoteTracksStockPolicy(t *testing.T) {
	lines := []shopCartLine{{Quantity: 1}}
	settings := bson.M{"decrementStock": false}
	untracked := shopOrderQuote("board", lines, 100, "EUR", settings)
	lines[0].StockTracked = true
	tracked := shopOrderQuote("board", lines, 100, "EUR", settings)
	delete(settings, "decrementStock")
	decrement := shopOrderQuote("board", lines, 100, "EUR", settings)
	if tracked == untracked || tracked == decrement {
		t.Fatal("checkout quote did not distinguish stock tracking and decrement policy")
	}
	settings["decrementStock"] = true
	if got := shopOrderQuote("board", lines, 100, "EUR", settings); got != decrement {
		t.Fatal("the default and explicitly enabled decrement policy should give the same quote")
	}
	settings["stockFieldId"] = "stock-a"
	originalField := shopOrderQuote("board", lines, 100, "EUR", settings)
	settings["stockFieldId"] = "stock-b"
	if shopOrderQuote("board", lines, 100, "EUR", settings) == originalField {
		t.Fatal("changing the stock field should invalidate the quote")
	}
}

func TestShopQuoteTracksOnlinePaymentSettings(t *testing.T) {
	settings := bson.M{"paymentMethods": bson.A{
		bson.M{"method": bson.M{"type": "link", "url": "https://example.test/first"}},
		bson.M{"method": bson.M{"type": "paypal", "user": "FirstSeller"}},
	}}
	original := shopOrderQuote("board", nil, 100, "EUR", settings)
	_, link := shopMethod(shopPaymentMethods(settings), "link")
	link["url"] = "https://example.test/second"
	changedLink := shopOrderQuote("board", nil, 100, "EUR", settings)
	_, paypal := shopMethod(shopPaymentMethods(settings), "paypal")
	paypal["user"] = "SecondSeller"
	if original == changedLink || changedLink == shopOrderQuote("board", nil, 100, "EUR", settings) {
		t.Fatal("changing the online payment destination should invalidate the quote")
	}
}

func TestShopOrderRecordReadsLegacyOrder(t *testing.T) {
	raw, err := bson.Marshal(bson.M{
		"currency": "EUR", "totalMinor": int64(1250),
		"lines": bson.A{bson.M{"cardId": "product", "quantity": 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var order shopOrderRecord
	if err := bson.Unmarshal(raw, &order); err != nil {
		t.Fatal(err)
	}
	if order.Currency != "EUR" || order.TotalMinor != 1250 || len(order.Lines) != 1 ||
		order.Lines[0].CardID != "product" || order.Lines[0].Quantity != 1 {
		t.Fatalf("legacy order did not retain its totals and lines: %+v", order)
	}
	if billing := order.Billing; billing.IssuerName != "" || billing.Reference != "" || len(billing.Instructions) != 0 {
		t.Fatalf("legacy order unexpectedly has billing details: %+v", billing)
	}
}

func TestShopSEPAPayload(t *testing.T) {
	method := bson.M{"name": "Fixture", "iban": "DE89370400440532013000", "bic": "COBADEFF"}
	const base = "BCD\n002\n1\nSCT\nCOBADEFF\nFixture\nDE89370400440532013000\nEUR25.00\n\n"
	for _, tc := range []struct{ name, reference, suffix string }{
		{"RF", "RF032026000024", "RF032026000024"},
		{"Belgian", "+++020/2600/04222+++", "\n+++020/2600/04222+++"},
		{"Finnish", "2026000422", "\n2026000422"},
		{"no reference", "", "\norder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := shopSEPAPayload(method, "25.00", "EUR", "order", tc.reference); got != base+tc.suffix {
				t.Fatalf("EPC payload: %q", got)
			}
		})
	}
	for _, amount := range []string{"0.01", "999999999.99"} {
		if got := shopSEPAPayload(method, amount, "EUR", "order", ""); !strings.Contains(got, "\nEUR"+amount+"\n") {
			t.Errorf("valid amount %s missing from payload: %q", amount, got)
		}
	}
	for _, amount := range []string{"0.00", "1000000000.00", "25,00", "25.001", "025.00"} {
		if got := shopSEPAPayload(method, amount, "EUR", "order", ""); got != "" {
			t.Errorf("invalid amount %s produced payload: %q", amount, got)
		}
	}
	withoutBIC := maps.Clone(method)
	delete(withoutBIC, "bic")
	const noBIC = "BCD\n002\n1\nSCT\n\nFixture\nDE89370400440532013000\nEUR25.00\n\n\norder"
	if got := shopSEPAPayload(withoutBIC, "25.00", "EUR", "order", ""); got != noBIC {
		t.Fatalf("EPC payload without a BIC: %q", got)
	}
	broken := maps.Clone(method)
	broken["name"] = "Some\tName"
	if got := shopSEPAPayload(broken, "25.00", "EUR", "order", ""); got != "" {
		t.Fatalf("recipient with control characters produced a payload: %q", got)
	}
	if got := shopSEPAPayload(method, "25.00", "USD", "order", ""); got != "" {
		t.Fatalf("non-EUR payload: %q", got)
	}
}

func TestShopSwissReference(t *testing.T) {
	if shopQRRDigit("21000000000313947143000901") != 7 {
		t.Fatal("Swiss QR reference check digit")
	}
	if shopSwissReference("bad") != "" {
		t.Fatal("invalid order ID")
	}
}

func TestShopFinnishCode(t *testing.T) {
	const iban = "FI7944052020036082"
	if got := shopFinnishCode(iban, "4883.15", "868516259619897", "fi"); got != "479440520200360820048831500000000868516259619897000000" {
		t.Fatal(got)
	}
	if got := shopFinnishCode(iban, "1000000.00", "RF18539007547034", "rf"); got != "579440520200360820000000018000000000539007547034000000" {
		t.Fatal(got)
	}
	if shopFinnishCode(iban, "1.00", "1232", "no") != "" {
		t.Fatal("foreign reference")
	}
}

// Reference outputs from WeKan regionalPaymentCodes.js.
func TestShopRegionalPayments(t *testing.T) {
	if got := shopPromptPay("081-234-5678", "40.00"); got != "00020101021229370016A000000677010111011300668123456785303764540540.005802TH6304FF6B" {
		t.Fatal(got)
	}
	if got := shopPromptPay("1234567890123", "40.00"); got != "00020101021229370016A000000677010111021312345678901235303764540540.005802TH6304DB0F" {
		t.Fatal(got)
	}
	if got := shopPromptPay("123456789012345", "40.00"); got != "00020101021229390016A00000067701011103151234567890123455303764540540.005802TH6304D71F" {
		t.Fatal(got)
	}
	if got := shopPayNow("91234567", "Shop Pte Ltd", "40.00", "1234567890123456789012345"); got != "00020101021226380009SG.PAYNOW010100211+659123456703010520400005303702540540.005802SG5912Shop Pte Ltd6009Singapore62290125123456789012345678901234563041FD3" {
		t.Fatal(got)
	}
	if got := shopPayNow("201234567a", "Shop Pte Ltd", "40.00", "1234567890123456789012345"); got != "00020101021226370009SG.PAYNOW010120210201234567A03010520400005303702540540.005802SG5912Shop Pte Ltd6009Singapore6229012512345678901234567890123456304BE1F" {
		t.Fatal(got)
	}
}

func TestShopVietQRAndFPS(t *testing.T) {
	if got := shopVietQR("970436", "0011001932418", "40", "order"); got != "00020101021238570010A00000072701270006970436011300110019324180208QRIBFTTA53037045402405802VN62090805order63048917" {
		t.Fatal(got)
	}
	if got := shopFPS("12345678", "", "40.00", "order"); got != "00020101021226280012hk.com.hkicl020812345678520400005303344540540.005802HK5902NA6002HK62090505order6304A6C9" {
		t.Fatal(got)
	}
	if got := shopFPS("+852 91234567", "", "40.00", "order"); got != "00020101021226330012hk.com.hkicl0313+852-91234567520400005303344540540.005802HK5902NA6002HK62090505order63043344" {
		t.Fatal(got)
	}
	if got := shopFPS("shop@example.org", "", "40.00", "order"); got != "00020101021226360012hk.com.hkicl0416shop@example.org520400005303344540540.005802HK5902NA6002HK62090505order63040195" {
		t.Fatal(got)
	}
}

func TestShopPlatbaAndZBP(t *testing.T) {
	if got := shopPlatba("CZ6508000000192000145399", "", "450.00", "Faktura *1*", "123456"); got != "SPD*1.0*ACC:CZ6508000000192000145399*AM:450.00*CC:CZK*MSG:Faktura %2A1%2A*X-VS:123456" {
		t.Fatal(got)
	}
	const account = "PL61109010140000071219812874"
	if got := shopZBP(account, "Firma Sp. z o.o.", "526-025-02-74", "123.45", "FV 1/2027"); got != "5260250274|PL|61109010140000071219812874|012345|Firma Sp. z o.o.|FV 1/2027|||" {
		t.Fatal(got)
	}
	if shopZBP(account, "Test", "", "10000.00", "") != "" || shopZBP(account, "Test", "", "9999.99", "") == "" {
		t.Fatal("PLN limit")
	}
}

func TestShopMNBAndIPS(t *testing.T) {
	const iban = "HU42117730161111101800000000"
	if got := shopMNB(iban, "GIBAHUHB", "Kft", "12344.50", "20270514", "Order"); got != "HCT\n001\n1\nGIBAHUHB\nKft\nHU42117730161111101800000000\nHUF12345\n20270514235959+1\n\nOrder"+strings.Repeat("\n", 7) {
		t.Fatal(got)
	}
	if shopMNB(iban, "GIBAHUHB", "Kft", "1.00", "", "") != "" {
		t.Fatal("missing expiry")
	}
	if got := shopIPS("845-0000040484987-83", "JP EPS BEOGRAD", "3553.00", "Racun 1", ""); got != "K:PR|V:01|C:1|R:845000004048498783|N:JP EPS BEOGRAD|I:RSD3553,00|SF:289|S:Racun 1" {
		t.Fatal(got)
	}
	if shopIPSAccount("160-5-11") != "160000000000000511" {
		t.Fatal("short account")
	}
}

func TestShopDanishLine(t *testing.T) {
	for ref, want := range map[string]string{
		"":                 "+71<000000000000422+01234567<",
		"RF242026000422":   "+71<002420260004229+01234567<",
		"9912345678901234": "+71<123456789012347+01234567<",
	} {
		if got := shopDanishLine("01234567", ref, 42); got != want {
			t.Fatalf("%s: %s", ref, got)
		}
	}
	if shopDanishLine("123", "", 42) != "" {
		t.Fatal("short creditor")
	}
}

func TestShopBillingEnabled(t *testing.T) {
	setting := bson.M{"featureApprovalRequired": true}
	user := bson.M{"teams": bson.A{bson.M{"teamId": "team"}}}
	if shopBillingEnabled(setting, user) {
		t.Fatal("unapproved billing")
	}
	setting["featureKnownKeys"] = bson.A{"billing"}
	if !shopBillingEnabled(setting, user) {
		t.Fatal("known billing")
	}
	setting["featureStates"] = bson.M{"billing": false}
	if shopBillingEnabled(setting, user) {
		t.Fatal("disabled billing")
	}
	user["featurePreview"] = true
	if !shopBillingEnabled(setting, user) {
		t.Fatal("pilot")
	}
	setting["featureProfiles"] = bson.A{bson.M{"_id": "teamProfile", "teamIds": bson.A{"team"}, "hidden": bson.A{"billing"}}, bson.M{"_id": "own"}}
	if shopBillingEnabled(setting, user) {
		t.Fatal("hidden by team profile")
	}
	user["featureProfileId"] = "own"
	if !shopBillingEnabled(setting, user) {
		t.Fatal("explicit profile must win")
	}
}

func TestShopInvoiceLines(t *testing.T) {
	lines := []shopOrderLine{{Title: "Tea", SKU: "T", Quantity: 2, LineMinor: 4000000000000000}, {Quantity: 1, LineMinor: 4000000000000000}}
	got := shopInvoiceLines(lines, 7000000000000001)
	if got[0]["amountMinor"] != int64(3500000000000001) || got[0]["unitMinor"] != nil || got[0]["title"] != "2 × Tea (T)" || got[1]["unitMinor"] != int64(3500000000000000) {
		t.Fatal(got)
	}
}

func TestShopWallet(t *testing.T) {
	wallet := shopWallet{"ethereum", "0xabababababababababababababababababababab"}
	if got := wallet.link("ETH", "0.00000001", "", ""); got != "ethereum:"+wallet.Address+"?value=10000000000" {
		t.Fatal(got)
	}
	if got := wallet.link("EUR", "10.00", "", ""); got != "ethereum:"+wallet.Address {
		t.Fatal(got)
	}
	wallet.Address += "?value=1"
	if wallet.link("EUR", "10.00", "", "") != "" {
		t.Fatal("accepted injected query")
	}
}

func TestShopPixPayload(t *testing.T) {
	method := bson.M{"key": "123e4567-e12b-12d1-a456-426655440000", "name": "Fulano de Tal", "city": "BRASILIA"}
	const want = "00020126580014br.gov.bcb.pix0136123e4567-e12b-12d1-a456-4266554400005204000053039865802BR5913Fulano de Tal6008BRASILIA62070503***63041D3D"
	if got := shopPixPayload(method, "", ""); got != want {
		t.Fatal(got)
	}
}

func TestShopSEPAImageQuietZone(t *testing.T) {
	payload := shopSEPAPayload(bson.M{"name": "A", "iban": "NO9386011117947"}, "1.00", "EUR", "o", "")
	data, ok := strings.CutPrefix(string(shopPaymentImage(payload)), "data:image/png;base64,")
	if !ok {
		t.Fatal("missing SEPA PNG")
	}
	img, err := png.Decode(base64.NewDecoder(base64.StdEncoding, strings.NewReader(data)))
	if err != nil {
		t.Fatal(err)
	}
	bounds := img.Bounds()
	const quiet = 16
	for y := 0; y < bounds.Dy(); y++ {
		for x := 0; x < bounds.Dx(); x++ {
			if x >= quiet && x < bounds.Dx()-quiet && y >= quiet && y < bounds.Dy()-quiet {
				continue
			}
			r, g, b, a := img.At(x, y).RGBA()
			if r != 65535 || g != 65535 || b != 65535 || a != 65535 {
				t.Fatalf("quiet zone pixel (%d,%d) is not opaque white", x, y)
			}
		}
	}
	r, _, _, _ := img.At(quiet, quiet).RGBA()
	if r != 0 {
		t.Fatal("top left finder pattern does not start after the quiet zone")
	}
}

func TestShopInstructionsOfferSEPAOnlyInEUR(t *testing.T) {
	settings := bson.M{"paymentMethods": bson.A{
		bson.M{"method": bson.M{"type": "sepa", "name": "Recipient", "iban": "DE89370400440532013000"}},
		bson.M{"method": bson.M{"type": "invoice", "details": "Invoice follows"}},
	}}
	euros := shopManualInstructions(settings, "en", "EUR")
	dollars := shopManualInstructions(settings, "en", "USD")
	if len(euros) != 2 || euros[1].Label != "SEPA" || len(dollars) != 1 || dollars[0] != euros[0] {
		t.Fatalf("unexpected payment instructions: EUR %v, USD %v", euros, dollars)
	}
}

func TestShopReference(t *testing.T) {
	// These values match WeKan's paymentReference(2026, 42, kind).
	for kind, want := range map[string]string{
		"rf": "RF242026000422", "fi": "2026000422", "be": "+++020/2600/04222+++",
		"no": "2026000428", "se": "20260004211", "none": "",
	} {
		if got := shopReference(2026, 42, kind); got != want {
			t.Errorf("%s reference: got %q, want %q", kind, got, want)
		}
	}
}

func TestShopBoardView(t *testing.T) {
	sink := newSMTPSink(t)
	t.Setenv("MAIL_URL", "smtp://"+sink.ln.Addr().String())
	t.Setenv("MAIL_FROM", "orders@example.test")
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "Shop fixture")
	update := func(collection, id string, fields bson.M) {
		t.Helper()
		if _, err := w.db.Collection(collection).UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": fields}); err != nil {
			t.Fatal(err)
		}
	}
	priceID, stockID, skuID, categoryID := randomID(), randomID(), randomID(), randomID()
	alternateStockID := randomID()
	settings := bson.M{"enabled": true, "title": "Storefront", "priceFieldId": priceID, "stockFieldId": stockID,
		"skuFieldId": skuID, "currency": "EUR"}
	update("boards", b.ID, bson.M{"permission": "public", "defaultPublicBoardView": "board-view-shop",
		"shopSettings": settings, "labels": bson.A{bson.M{"_id": categoryID, "name": "Category fixture"}}})
	for _, field := range []bson.M{
		{"_id": priceID, "type": "number"},
		{"_id": stockID, "type": "number"},
		{"_id": alternateStockID, "type": "number"},
		{"_id": skuID, "type": "text", "adminOnly": true},
	} {
		field["boardIds"] = bson.A{b.ID}
		if _, err := w.db.Collection("customFields").InsertOne(ctx, field); err != nil {
			t.Fatal(err)
		}
	}
	update("cards", b.Card, bson.M{"title": "Listed product", "description": "**Fixture description**",
		"labelIds": bson.A{categoryID}, "customFields": bson.A{
			bson.M{"_id": priceID, "value": "12,50"}, bson.M{"_id": stockID, "value": 0},
			bson.M{"_id": skuID, "value": "private-sku-fixture"},
		}})
	guest := w.client(t)
	url := w.srv.URL + "/b/" + b.ID + "/shop-fixture"
	res, page := get(t, guest, url)
	if res.StatusCode != http.StatusOK || !strings.Contains(page, "shop-products") ||
		!strings.Contains(page, "12.50 EUR") || !strings.Contains(page, "Category fixture") {
		t.Fatalf("shop landing: %d %s", res.StatusCode, page)
	}
	res, page = get(t, guest, url+"?view=shop&category="+categoryID+"&product="+b.Card)
	if res.StatusCode != http.StatusOK || !strings.Contains(page, "<strong>Fixture description</strong>") ||
		strings.Contains(page, "private-sku-fixture") || !strings.Contains(page, tr("en", "shop-sold-out")) {
		t.Fatalf("shop product: %d %s", res.StatusCode, page)
	}
	update("cards", b.Card, bson.M{"customFields": bson.A{
		bson.M{"_id": priceID, "value": "12,50"}, bson.M{"_id": stockID, "value": 3},
	}})
	cartAction := url + "/shop/cart"
	cartForm := map[string][]string{"product": {b.Card}, "quantity": {"2"}, "add": {"1"}}
	res, _ = post(t, guest, cartAction, cartForm)
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("cart update: %d", res.StatusCode)
	}
	res, page = get(t, guest, url+"?view=shop&cart=1")
	if res.StatusCode != http.StatusOK || !strings.Contains(page, "25.00 EUR") ||
		!strings.Contains(page, "Listed product") || res.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("cart from shop product: %d %s", res.StatusCode, page)
	}
	orders := newRESTBoard(t, w, login(t, w, "ann"), "Order destination")
	update("boards", b.ID, bson.M{"shopSettings.ordersBoardId": orders.ID,
		"shopSettings.ordersListId": orders.List, "shopSettings.termsUrl": "https://example.test/terms"})
	checkoutURL := url + "?view=shop&checkout=1"
	res, page = get(t, guest, checkoutURL)
	if res.StatusCode != http.StatusOK || strings.Contains(page, "shop-checkout-review") ||
		!strings.Contains(page, tr("en", "shop-login-to-order")) {
		t.Fatalf("guest checkout must be enabled: %d %s", res.StatusCode, page)
	}
	update("boards", b.ID, bson.M{"shopSettings.guestCheckout": true})
	res, page = get(t, guest, checkoutURL)
	if res.StatusCode != http.StatusOK || !strings.Contains(page, "shop-checkout-review") ||
		!strings.Contains(page, "25.00 EUR") || !strings.Contains(page, "https://example.test/terms") ||
		strings.Contains(page, "Order destination") {
		t.Fatalf("checkout review: %d %s", res.StatusCode, page)
	}
	if strings.Contains(page, `name="quote"`) != w.s.shopTransactions(ctx) {
		t.Fatal("tracked checkout must require verified rollback")
	}
	blockedOrder := url + "/shop/order"
	blockedNonce := randomID()
	blockedForm := map[string][]string{
		"id": {blockedNonce}, "name": {"Test customer"}, "email": {"test@example.test"}, "acceptTerms": {"1"},
	}
	if res, page = post(t, guest, blockedOrder, blockedForm); res.StatusCode != http.StatusConflict {
		t.Fatalf("checkout with stock decrement enabled: %d %s", res.StatusCode, page)
	}
	assertStock := func(fieldID string) {
		t.Helper()
		product := w.s.findDoc(ctx, "cards", bson.M{"_id": b.Card})
		for _, field := range fieldValues(product) {
			if docString(field, "_id") == fieldID {
				if stock, ok := shopNumber(field["value"]); !ok || stock != 3 {
					t.Fatalf("checkout changed stock for %s: %v", fieldID, field["value"])
				}
				return
			}
		}
		t.Fatalf("checkout removed stock field %s", fieldID)
	}
	assertStock(stockID)
	if count, err := w.db.Collection("cards").CountDocuments(ctx, bson.M{"_id": shopOrderID(b.ID, blockedNonce)}); err != nil || count != 0 {
		t.Fatalf("blocked checkout created an order: count=%d, error=%v", count, err)
	}
	update("customFields", skuID, bson.M{"adminOnly": false})
	update("cards", b.Card, bson.M{"customFields": bson.A{
		bson.M{"_id": priceID, "value": "12,50"}, bson.M{"_id": skuID, "value": "TEST-SKU"},
		bson.M{"_id": stockID, "value": 3},
		bson.M{"_id": alternateStockID, "value": 3},
	}})
	update("boards", b.ID, bson.M{"shopSettings.decrementStock": false})
	update("boards", b.ID, bson.M{
		"shopSettings.paymentTermsDays": "21", "shopSettings.penaltyInterestPercent": "7.25",
		"shopSettings.pricesIncludeVat": true, "shopSettings.vatPercent": 25, "shopSettings.billingIssuerName": "Shop <issuer>", "shopSettings.billingIssuerCountry": "FI",
		"shopSettings.billingIssuerEmail":      "store@example.org",
		"shopSettings.billingIssuerPhone":      "+358 555 222",
		"shopSettings.billingIssuerWebsite":    "https://store.example.org",
		"shopSettings.billingIssuerBusinessID": "BIZ-FIXTURE", "shopSettings.billingIssuerVATID": "VAT-FIXTURE",
		"shopSettings.billingIssuerAddress": "Shop Lane\nSuite <2>",
		"shopSettings.billingFooter":        "Thank you <buyer>",
		"shopSettings.paymentMethods": bson.A{
			bson.M{"id": "link", "enabled": true,
				"method": bson.M{"type": "link", "label": "Pay <online>", "url": "https://pay.example.test/order?number={number}&amount={amount}&currency={currency}&reference={reference}"}},
			bson.M{"id": "bank", "enabled": true,
				"method": bson.M{"type": "bank-transfer", "name": "Shop test recipient", "details": "Account fixture"}},
			bson.M{"id": "sepa", "enabled": true, "method": bson.M{
				"type": "sepa", "name": "SEPA fixture recipient", "iban": "de89 3704 0044 0532 0130 00", "bic": "cobadeff",
			}},
			bson.M{"id": "invoice", "enabled": true, "method": bson.M{"type": "invoice", "details": "Invoice follows by email"}},
			bson.M{"id": "cash", "enabled": true, "method": bson.M{"type": "cash", "details": "Pay at pickup"}},
			bson.M{"id": "other", "enabled": true, "method": bson.M{"type": "other", "label": "Store credit", "details": "Present your voucher"}},
			bson.M{"id": "paypal", "enabled": true, "method": bson.M{"type": "paypal", "user": "TestSeller"}},
		},
	})
	update("boards", b.ID, bson.M{"shopSettings.currency": "USD"})
	res, page = get(t, guest, checkoutURL)
	if res.StatusCode != http.StatusOK || !strings.Contains(page, "25.00 USD") ||
		!strings.Contains(page, "Invoice follows by email") || !strings.Contains(page, `name="quote"`) ||
		strings.Contains(page, "SEPA fixture recipient") || strings.Contains(page, "DE89370400440532013000") {
		t.Fatalf("non-euro checkout payment options: %d %s", res.StatusCode, page)
	}
	update("boards", b.ID, bson.M{"shopSettings.currency": "EUR"})
	res, page = get(t, guest, checkoutURL)
	nonce := regexp.MustCompile(`name="id" value="([A-Za-z0-9_-]+)"`).FindStringSubmatch(page)
	quote := regexp.MustCompile(`name="quote" value="([0-9a-f]+)"`).FindStringSubmatch(page)
	if res.StatusCode != http.StatusOK || len(nonce) != 2 || len(quote) != 2 ||
		!strings.Contains(page, "Shop &lt;issuer&gt;") || !strings.Contains(page, "VAT-FIXTURE") ||
		!strings.Contains(page, "Thank you &lt;buyer&gt;") || !strings.Contains(page, "Suite &lt;2&gt;") || !strings.Contains(page, "Invoice follows by email") ||
		!strings.Contains(page, "Account fixture") ||
		!strings.Contains(page, "DE89370400440532013000") || !strings.Contains(page, "COBADEFF") || !strings.Contains(page, "Pay at pickup") ||
		!strings.Contains(page, "Present your voucher") || !strings.Contains(page, "Pay &lt;online&gt;") ||
		!strings.Contains(page, tr("en", msg("billing-method-paypal"))) ||
		strings.Contains(page, "https://pay.example.test/order") || strings.Contains(page, "https://paypal.me/TestSeller") {
		t.Fatalf("order form: %d %s", res.StatusCode, page)
	}
	request, err := http.NewRequest(http.MethodGet, checkoutURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Accept-Language", "fi")
	localized, err := guest.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	finnish, err := io.ReadAll(localized.Body)
	localized.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if localized.StatusCode != http.StatusOK || !strings.Contains(string(finnish), "Laskuttaja Shop &lt;issuer&gt;") ||
		!strings.Contains(string(finnish), "Maksuehto päivinä 21") || !strings.Contains(string(finnish), "Viivästyskorko 7.25%") || !strings.Contains(string(finnish), "Y-tunnus BIZ-FIXTURE") || !strings.Contains(string(finnish), "store@example.org") || !strings.Contains(string(finnish), "ALV-numero VAT-FIXTURE") ||
		!strings.Contains(string(finnish), `name="quote" value="`+quote[1]+`"`) {
		t.Fatal("Finnish checkout did not render billing labels with the same quote")
	}
	var cookie *http.Cookie
	for _, candidate := range guest.Jar.Cookies(res.Request.URL) {
		if candidate.Name == shopCartCookie(b.ID) {
			cookie = candidate
		}
	}
	if cookie == nil {
		t.Fatal("missing cart cookie")
	}
	cookie.Path = "/b/" + b.ID + "/"
	form := map[string][]string{"id": {nonce[1]}, "quote": {quote[1]}, "name": {"Test customer"}, "email": {"test@example.test"}, "acceptTerms": {"1"}}
	form["phone"] = []string{"+358 123"}
	form["address"] = []string{"1 Delivery Lane\r\nSecond floor"}
	form["note"] = []string{"![literal](https://example.test/image.png)"}
	orderURL := url + "/shop/order"
	update("boards", b.ID, bson.M{"shopSettings.reverseCharge": true})
	if res, page = post(t, guest, orderURL, form); res.StatusCode != http.StatusConflict ||
		!strings.Contains(page, tr("en", msg("shop-price-changed"))) {
		t.Fatal("an old quote survived the reverse charge change")
	}
	for _, included := range []bool{false, true} {
		update("boards", b.ID, bson.M{"shopSettings.pricesIncludeVat": included})
		res, page = get(t, guest, checkoutURL)
		if res.StatusCode != http.StatusOK || !strings.Contains(page, tr("en", msg("billing-reverse-charge"))) ||
			!strings.Contains(page, "VAT 0.00 EUR") || !strings.Contains(page, "25.00 EUR") {
			t.Fatal("reverse charge review did not keep catalog prices and show zero VAT")
		}
	}
	update("boards", b.ID, bson.M{"shopSettings.reverseCharge": false})

	update("boards", b.ID, bson.M{"shopSettings.decrementStock": true})
	if res, page = post(t, guest, orderURL, form); res.StatusCode != http.StatusConflict {
		t.Fatalf("checkout accepted a quote after stock decrements were enabled: %d %s", res.StatusCode, page)
	}
	if count, err := w.db.Collection("cards").CountDocuments(ctx, bson.M{"_id": shopOrderID(b.ID, nonce[1])}); err != nil || count != 0 {
		t.Fatalf("stock policy change created an order: count=%d, error=%v", count, err)
	}
	update("boards", b.ID, bson.M{"shopSettings.decrementStock": false})
	for _, change := range []struct{ field, original, updated string }{
		{"billingIssuerAddress", "Shop Lane\nSuite <2>", "Updated invoicer address"},
		{"paymentTermsDays", "21", "30"},
		{"penaltyInterestPercent", "7.25", "0"},
		{"billingIssuerCountry", "FI", "DE"},
		{"billingIssuerEmail", "store@example.org", "other@example.org"},
		{"billingIssuerPhone", "+358 555 222", "+49 222"},
		{"billingIssuerWebsite", "https://store.example.org", "https://other.example.org"},
		{"billingFooter", "Thank you <buyer>", "Updated receipt footer"},
		{"referenceType", "rf", "fi"},
		{"stockFieldId", stockID, alternateStockID},
	} {
		key := "shopSettings." + change.field
		update("boards", b.ID, bson.M{key: change.updated})
		if res, page = post(t, guest, orderURL, form); res.StatusCode != http.StatusConflict ||
			!strings.Contains(page, tr("en", msg("shop-price-changed"))) {
			t.Fatalf("checkout accepted an outdated %s: %d %s", change.field, res.StatusCode, page)
		}
		if count, err := w.db.Collection("cards").CountDocuments(ctx, bson.M{"_id": shopOrderID(b.ID, nonce[1])}); err != nil || count != 0 {
			t.Fatalf("change to %s created an order: count=%d, error=%v", change.field, count, err)
		}
		assertStock(stockID)
		assertStock(alternateStockID)
		update("boards", b.ID, bson.M{key: change.original})
	}
	var originalSettings struct {
		ShopSettings struct {
			PaymentMethods bson.A `bson:"paymentMethods"`
		} `bson:"shopSettings"`
	}
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&originalSettings); err != nil {
		t.Fatal(err)
	}
	update("boards", b.ID, bson.M{"shopSettings.paymentMethods": bson.A{
		bson.M{"id": "cash", "enabled": true, "method": bson.M{"type": "cash", "details": "Updated pickup instructions"}},
	}})
	if res, page = post(t, guest, orderURL, form); res.StatusCode != http.StatusConflict ||
		!strings.Contains(page, tr("en", msg("shop-price-changed"))) {
		t.Fatalf("checkout accepted outdated payment instructions: %d %s", res.StatusCode, page)
	}
	if count, err := w.db.Collection("cards").CountDocuments(ctx, bson.M{"_id": shopOrderID(b.ID, nonce[1])}); err != nil || count != 0 {
		t.Fatalf("payment instructions change created an order: count=%d, error=%v", count, err)
	}
	for _, kind := range []string{"link", "paypal", "bank-transfer", "sepa"} {
		methods := slices.Clone(originalSettings.ShopSettings.PaymentMethods)
		index, _ := shopMethod(methods, kind)
		if index < 0 {
			t.Fatalf("checkout fixture lacks active %s", kind)
		}
		entry := maps.Clone(asM(methods[index]))
		entry["enabled"] = false
		methods[index] = entry
		update("boards", b.ID, bson.M{"shopSettings.paymentMethods": methods})
		if res, page = post(t, guest, orderURL, form); res.StatusCode != http.StatusConflict ||
			!strings.Contains(page, tr("en", msg("shop-price-changed"))) {
			t.Fatalf("checkout accepted an outdated quote with %s disabled: %d %s", kind, res.StatusCode, page)
		}
		if count, err := w.db.Collection("cards").CountDocuments(ctx, bson.M{"_id": shopOrderID(b.ID, nonce[1])}); err != nil || count != 0 {
			t.Fatalf("disabling %s accepted an order: count=%d, error=%v", kind, count, err)
		}
	}
	update("boards", b.ID, bson.M{"shopSettings.paymentMethods": originalSettings.ShopSettings.PaymentMethods})
	form["quote"] = []string{"stale"}
	if res, _ = post(t, guest, orderURL, form); res.StatusCode != http.StatusConflict {
		t.Fatalf("accepted a stale quote: %d", res.StatusCode)
	}
	res, page = get(t, guest, checkoutURL)
	quote = regexp.MustCompile(`name="quote" value="([0-9a-f]+)"`).FindStringSubmatch(page)
	if res.StatusCode != http.StatusOK || len(quote) != 2 {
		t.Fatalf("checkout reload after payment changes: %d %s", res.StatusCode, page)
	}
	form["quote"] = []string{quote[1]}
	qrSource := regexp.MustCompile(`src="(data:image/png;base64,[^"]+)"`)
	var originalQR string
	for attempt := 0; attempt < 2; attempt++ {
		if res, page = post(t, guest, orderURL, form); res.StatusCode != http.StatusCreated || !strings.Contains(page, "https://pay.example.test/order?number=") ||
			!strings.Contains(page, "Thank you &lt;buyer&gt;") || !strings.Contains(page, "Suite &lt;2&gt;") || !strings.Contains(page, "VAT-FIXTURE") || !strings.Contains(page, "Shop &lt;issuer&gt;") || !strings.Contains(page, "20.00 EUR") || !strings.Contains(page, " 5.00 EUR") || !strings.Contains(page, "Pay &lt;online&gt;") || !strings.Contains(page, "amount=25.00&amp;currency=EUR&amp;reference=RF") ||
			!strings.Contains(page, "Shop test recipient") || !strings.Contains(page, "Account fixture") ||
			!strings.Contains(page, "DE89370400440532013000") || !strings.Contains(page, "COBADEFF") || !strings.Contains(page, "Invoice follows by email") || !strings.Contains(page, "Pay at pickup") || !strings.Contains(page, "Store credit") || !strings.Contains(page, "Present your voucher") || !strings.Contains(page, "https://paypal.me/TestSeller/25.00EUR") || !regexp.MustCompile(`(?s)<section class="shop-payment-instructions">\s*<h2>SEPA</h2>[^<]*<p>SEPA fixture recipient</p>\s*<pre>[^<]+</pre>\s*<img[^>]+src="data:image/png;base64,iVBORw0KGgo`).MatchString(page) {
			t.Fatalf("order submission: %d %s", res.StatusCode, page)
		}
		qr := qrSource.FindString(page)
		if attempt == 0 {
			originalQR = qr
			withoutSEPA := slices.DeleteFunc(slices.Clone(originalSettings.ShopSettings.PaymentMethods), func(raw any) bool {
				return asM(asM(raw)["method"])["type"] == "sepa"
			})
			update("boards", b.ID, bson.M{"shopSettings.paymentMethods": withoutSEPA})
			update("boards", b.ID, bson.M{
				"shopSettings.billingIssuerName": "Changed issuer", "shopSettings.billingIssuerBusinessID": "CHANGED-BIZ", "shopSettings.billingIssuerVATID": "CHANGED-ID",
				"shopSettings.billingIssuerAddress": "Changed address", "shopSettings.billingFooter": "Changed footer",
			})
		} else if qr == "" || qr != originalQR {
			t.Fatal("replayed receipt changed the original SEPA QR image")
		} else if strings.Contains(page, "Changed footer") {
			t.Fatal("order retry rendered the current footer instead of the saved receipt")
		}
	}
	form["note"] = []string{"mismatched retry"}
	if res, _ = post(t, guest, orderURL, form); res.StatusCode != http.StatusConflict {
		t.Fatalf("mismatched order replay exposed a receipt: %d", res.StatusCode)
	}
	if count, err := w.db.Collection("cards").CountDocuments(ctx, bson.M{"boardId": orders.ID, "title": bson.M{"$regex": "^Order "}}); err != nil || count != 1 {
		t.Fatalf("order card count: %d %v", count, err)
	}
	messages := sink.messages()
	if len(messages) != 1 || !strings.Contains(messages[0], "test@example.test") ||
		!strings.Contains(messages[0], "Pay <online>") || !strings.Contains(messages[0], "Account fixture") ||
		!strings.Contains(messages[0], "DE89370400440532013000") || !strings.Contains(messages[0], "COBADEFF") || !strings.Contains(messages[0], "Invoice follows by email") || !strings.Contains(messages[0], "Pay at pickup") || !strings.Contains(messages[0], "Present your voucher") || !strings.Contains(messages[0], "https://paypal.me/TestSeller/25.00EUR") || !strings.Contains(messages[0], "20.00 EUR") || !strings.Contains(messages[0], " 5.00 EUR") || !strings.Contains(messages[0], "25.00 EUR") || strings.Contains(messages[0], "Delivery Lane") {
		t.Fatalf("expected one order receipt containing the total, without the address: %d messages", len(messages))
	}
	for _, detail := range []string{"Shop <issuer>", "BIZ-FIXTURE", "VAT-FIXTURE", "Shop Lane", "Suite <2>", "Thank you <buyer>"} {
		if !strings.Contains(messages[0], detail) {
			t.Errorf("confirmation email lost invoicer detail %q", detail)
		}
	}
	styleResponse, stylesheet := get(t, guest, w.srv.URL+"/static/wekan.css")
	if styleResponse.StatusCode != http.StatusOK ||
		!regexp.MustCompile(`(?s)\.shop-payment-qr\s*\{[^}]*max-width:\s*100%`).MatchString(stylesheet) ||
		!regexp.MustCompile(`(?s)@media print\s*\{\s*\.shop-payment-instructions\s*\{[^}]*break-inside:\s*avoid`).MatchString(stylesheet) {
		t.Fatal("the served stylesheet is missing the receipt QR sizing or print rule")
	}
	var saved struct {
		Card      `bson:",inline"`
		Order     shopOrderRecord `bson:"shopOrder"`
		Reference string          `bson:"shopPaymentReference"`
	}
	if err := w.db.Collection("cards").FindOne(ctx, bson.M{"boardId": orders.ID,
		"title": bson.M{"$regex": "^Order "}}).Decode(&saved); err != nil {
		t.Fatal(err)
	}
	if saved.Order.Currency != "EUR" || saved.Order.NetMinor != 2000 || saved.Order.VATMinor != 500 ||
		saved.Order.TotalMinor != 2500 || len(saved.Order.Lines) != 1 {
		t.Fatalf("incorrect saved amounts: %+v", saved.Order)
	}
	line := saved.Order.Lines[0]
	if line.StockFieldID != stockID {
		t.Fatalf("order stock field: got %q, want %q", line.StockFieldID, stockID)
	}
	if line.CardID != b.Card || line.Title != "Listed product" || line.SKU != "TEST-SKU" || line.Quantity != 2 || line.UnitMinor != 1250 || line.LineMinor != 2500 ||
		saved.Reference == "" || !strings.Contains(saved.Description, saved.Reference) {
		t.Fatalf("incorrect saved line or reference: %+v, %q", line, saved.Reference)
	}
	wantBilling := shopOrderBilling{
		IssuerName: "Shop <issuer>", BusinessID: "BIZ-FIXTURE", VATID: "VAT-FIXTURE",
		Address: "Shop Lane\nSuite <2>", Footer: "Thank you <buyer>",
	}
	billing := saved.Order.Billing
	wantSEPA := "BCD\n002\n1\nSCT\nCOBADEFF\nSEPA fixture recipient\nDE89370400440532013000\nEUR25.00\n\n" + saved.Reference
	if billing.SEPAPayload != wantSEPA {
		t.Errorf("saved SEPA payload: %q, want %q", billing.SEPAPayload, wantSEPA)
	}
	if billing.Reference != saved.Reference || !strings.Contains(billing.PaymentLink, "https://pay.example.test/order?number=") ||
		billing.PayPalLink != "https://paypal.me/TestSeller/25.00EUR" || len(billing.Instructions) != 5 ||
		billing.Instructions[4] != (shopInstructions{"SEPA", "SEPA fixture recipient", "DE89370400440532013000\nCOBADEFF"}) {
		t.Errorf("saved payment details: %+v", billing)
	}
	if billing.Terms == nil || billing.Terms.Days != 21 || billing.Terms.Rate != 7.25 || billing.BusinessID != wantBilling.BusinessID ||
		billing.Country != "FI" ||
		billing.Email != "store@example.org" ||
		billing.Phone != "+358 555 222" ||
		billing.Website != "https://store.example.org" ||
		billing.IssuerName != wantBilling.IssuerName || billing.VATID != wantBilling.VATID ||
		billing.Address != wantBilling.Address || billing.Footer != wantBilling.Footer {
		t.Errorf("saved billing details changed after checkout: %+v", saved.Order.Billing)
	}
	for _, text := range []string{"    https://pay.example.test/order?number=", "    https://paypal.me/TestSeller/25.00EUR", "    Invoice follows by email", "    Account fixture", "    DE89370400440532013000", "    COBADEFF", "    Present your voucher", "    Thank you <buyer>", "    Shop Lane\n    Suite <2>", "    FI", "    store@example.org", "    +358 555 222", "    https://store.example.org", "Payment terms in days: 21", "Penalty interest: 7.25%", "    BIZ-FIXTURE", "    VAT-FIXTURE", "    Shop <issuer>", " 20.00 EUR", " 5.00 EUR", " 25.00 EUR", "+358 123", "    1 Delivery Lane\n    Second floor", "    ![literal]"} {
		if !strings.Contains(saved.Description, text) {
			t.Fatalf("order card lost %q", text)
		}
	}
	if strings.Contains(string(viewer(saved.Description)), "<img") {
		t.Fatal("buyer text rendered a remote image")
	}
	assertStock(stockID)
	assertStock(alternateStockID)
	guest.Jar.SetCookies(res.Request.URL, []*http.Cookie{cookie})

	update("boards", b.ID, bson.M{"shopSettings.reverseCharge": true})
	res, page = get(t, guest, checkoutURL)
	reverseID := regexp.MustCompile(`name="id" value="([A-Za-z0-9_-]+)"`).FindStringSubmatch(page)
	reverseQuote := regexp.MustCompile(`name="quote" value="([0-9a-f]+)"`).FindStringSubmatch(page)
	if len(reverseID) != 2 || len(reverseQuote) != 2 {
		t.Fatal("missing reverse charge checkout form")
	}
	form["id"], form["quote"] = []string{reverseID[1]}, []string{reverseQuote[1]}
	res, page = post(t, guest, orderURL, form)
	notice := tr("en", msg("billing-reverse-charge"))
	if res.StatusCode != http.StatusCreated || !strings.Contains(page, notice) || !strings.Contains(page, "VAT 0.00 EUR") {
		t.Fatalf("reverse charge receipt missing or incorrect: %d", res.StatusCode)
	}
	if err := w.db.Collection("cards").FindOne(ctx, bson.M{"boardId": orders.ID, "_id": shopOrderID(b.ID, reverseID[1])}).Decode(&saved); err != nil {
		t.Fatal(err)
	}
	if !saved.Order.Billing.ReverseCharge || saved.Order.NetMinor != 2500 || saved.Order.TotalMinor != 2500 ||
		saved.Order.VATMinor != 0 || !strings.Contains(saved.Description, notice) {
		t.Fatalf("incorrect reverse charge order: %+v", saved.Order)
	}
	guest.Jar.SetCookies(res.Request.URL, []*http.Cookie{cookie})
	update("boards", b.ID, bson.M{"shopSettings.reverseCharge": false})
	update("boards", orders.ID, bson.M{"permission": "public"})
	res, page = get(t, guest, checkoutURL)
	if res.StatusCode != http.StatusOK || strings.Contains(page, "shop-checkout-review") {
		t.Fatalf("checkout to a public destination: %d", res.StatusCode)
	}

	update("cards", b.Card, bson.M{"customFields": bson.A{
		bson.M{"_id": priceID, "value": "13"}, bson.M{"_id": stockID, "value": 3},
	}})
	res, page = get(t, guest, url+"?view=shop&cart=1")
	if res.StatusCode != http.StatusOK || !strings.Contains(page, "26.00 EUR") || strings.Contains(page, "25.00 EUR") {
		t.Fatalf("cart did not use current product price: %d", res.StatusCode)
	}
	update("boards", b.ID, bson.M{"shopSettings.vatPercent": 25.5, "shopSettings.pricesIncludeVat": false})
	res, page = get(t, guest, url+"?view=shop&cart=1")
	if res.StatusCode != http.StatusOK || !strings.Contains(page, "6.63 EUR") || !strings.Contains(page, "32.63 EUR") {
		t.Fatalf("cart VAT total: %d %s", res.StatusCode, page)
	}
	res, _ = post(t, guest, cartAction, map[string][]string{"product": {b.Card}, "quantity": {"0"}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("cart remove: %d", res.StatusCode)
	}
	res, page = get(t, guest, url+"?view=shop&cart=1")
	if res.StatusCode != http.StatusOK || !strings.Contains(page, tr("en", "shop-cart-empty")) {
		t.Fatalf("cart item removed: %d", res.StatusCode)
	}

	update("customFields", priceID, bson.M{"adminOnly": true})
	res, page = get(t, guest, url)
	if res.StatusCode != http.StatusOK || strings.Contains(page, "12.50 EUR") || strings.Contains(page, "Listed product") {
		t.Fatalf("restricted price field leaked: %d", res.StatusCode)
	}
}

func TestShopSettingsEditor(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "Shop config")
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true})
	orders := newRESTBoard(t, w, login(t, w, "ann"), "Private orders")
	public := newRESTBoard(t, w, login(t, w, "ann"), "Public destination")
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": public.ID},
		bson.M{"$set": bson.M{"permission": "public"}}); err != nil {
		t.Fatal(err)
	}
	price := randomID()
	if _, err := w.db.Collection("customFields").InsertOne(ctx, bson.M{
		"_id": price, "name": "Catalog price", "type": "number", "boardIds": bson.A{b.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{
		"$set": bson.M{"shopSettings.guestCheckout": true, "shopSettings.paymentMethods": bson.A{
			bson.M{"id": "sepa-fixture", "enabled": true, "method": bson.M{
				"type": "sepa", "name": "Fixture recipient", "iban": "fixture-iban", "bic": "fixture-bic",
			}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	annClient, bobClient := w.client(t), w.client(t)
	w.signIn(t, annClient, "ann", "pw")
	w.signIn(t, bobClient, "bob", "pw")
	address := w.srv.URL + "/b/" + b.ID + "/shop-config/shop/settings"
	form := url.Values{"title": {"New catalog"}, "currency": {"kwd"}, "priceFieldId": {price},
		"enabled": {"1"}, "publicDefault": {"1"}, "saleListIds": {b.List},
		"ordersListId": {orders.List}, "guestCheckout": {"1"}, "decrementStock": {"1"}, "termsUrl": {"https://example.test/terms"}}
	form.Set("billingIssuerName", "  Shop <issuer>  ")
	form.Set("billingIssuerBusinessID", " BIZ-FIXTURE ")
	form.Set("billingIssuerVATID", " VAT-FIXTURE ")
	form.Set("billingFooter", "Thank you <buyer>")
	form.Set("billingIssuerAddress", " Shop Lane\r\nSuite <2> ")
	form.Set("bankName", "Shop test recipient")
	form.Set("bankDetails", "Account fixture")
	form.Set("invoiceDetails", "Invoice follows by email")
	form.Set("cashDetails", "Pay at pickup")
	form.Set("otherLabel", "Store credit")
	form.Set("otherDetails", "Present your voucher")
	form.Set("paypalUser", "TestSeller")
	form.Set("chequeDetails", "Mail to Shop")
	form.Set("paymentLinkLabel", "Online checkout")
	form.Set("paymentLink", "https://pay.example.test/order?n={number}")
	if res, _ := post(t, bobClient, address, form); res.StatusCode != http.StatusForbidden {
		t.Fatalf("member entered the editor: %d", res.StatusCode)
	}
	res, page := get(t, annClient, address)
	if res.StatusCode != http.StatusOK || !strings.Contains(page, "Catalog price") || !strings.Contains(page, "Account holder") || !strings.Contains(page, `name="enabled"`) {
		t.Fatalf("shop settings form: %d %s", res.StatusCode, page)
	}
	request, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Accept-Language", "fi")
	localized, err := annClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	finnish, err := io.ReadAll(localized.Body)
	localized.Body.Close()
	if err != nil || localized.StatusCode != http.StatusOK ||
		!regexp.MustCompile(`Tilin omistaja\s*<input[^>]+name="sepaName"`).Match(finnish) {
		t.Fatalf("Finnish SEPA account holder label: status %d, error %v", localized.StatusCode, err)
	}
	if res, _ := post(t, annClient, address, form); res.StatusCode != http.StatusOK && res.StatusCode != http.StatusSeeOther {
		t.Fatalf("shop settings save: %d", res.StatusCode)
	}
	res, page = get(t, annClient, address)
	if res.StatusCode != http.StatusOK || !strings.Contains(page, "Suite &lt;2&gt;") || !strings.Contains(page, "VAT-FIXTURE") || !strings.Contains(page, "Shop &lt;issuer&gt;") || !strings.Contains(page, "Invoice follows by email") || !strings.Contains(page, "Online checkout") || !strings.Contains(page, "New catalog") || !strings.Contains(page, "Store credit") || !strings.Contains(page, "Present your voucher") ||
		!strings.Contains(page, `value="1" checked`) || !strings.Contains(page, `value="`+price+`" selected`) {
		t.Fatalf("shop settings reload: %d %s", res.StatusCode, page)
	}
	form.Set("billingIssuerName", "Invalid\nissuer")
	if res, _ := post(t, annClient, address, form); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("accepted a multiline invoicer name: %d", res.StatusCode)
	}
	form.Del("billingIssuerName")
	form.Set("ordersListId", public.List)
	if res, _ := post(t, annClient, address, form); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("accepted a public order destination: %d", res.StatusCode)
	}
	form.Set("ordersListId", orders.List)
	form.Set("termsUrl", "javascript:alert(1)")
	if res, _ := post(t, annClient, address, form); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("accepted unsafe terms URL: %d", res.StatusCode)
	}
	form.Set("termsUrl", "https://example.test/terms")
	form.Set("priceFieldId", "foreign")
	if res, _ := post(t, annClient, address, form); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("accepted a foreign custom field: %d", res.StatusCode)
	}
	var board bson.M
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&board); err != nil {
		t.Fatal(err)
	}
	settings := asM(board["shopSettings"])
	index, sepa := shopMethod(shopPaymentMethods(settings), "sepa")
	if index < 0 || sepa["name"] != "Fixture recipient" || sepa["iban"] != "fixture-iban" ||
		sepa["bic"] != "fixture-bic" || asM(shopPaymentMethods(settings)[index])["id"] != "sepa-fixture" {
		t.Fatal("saving the Shop settings changed the existing SEPA method")
	}
	_, other := shopMethod(shopPaymentMethods(settings), "other")
	if other["label"] != "Store credit" || other["details"] != "Present your voucher" {
		t.Fatalf("other payment instructions were lost: %v", other)
	}
	_, bank := shopMethod(shopPaymentMethods(settings), "bank-transfer")
	_, link := shopMethod(shopPaymentMethods(settings), "link")
	_, cash := shopMethod(shopPaymentMethods(settings), "cash")
	_, cheque := shopMethod(shopPaymentMethods(settings), "cheque")
	_, paypal := shopMethod(shopPaymentMethods(settings), "paypal")
	if paypal["user"] != "TestSeller" || cash["details"] != "Pay at pickup" || cheque["details"] != "Mail to Shop" {
		t.Fatalf("manual payment instructions were lost: %v", settings["paymentMethods"])
	}
	if bank["details"] != "Account fixture" || link["url"] != "https://pay.example.test/order?n={number}" || link["label"] != "Online checkout" {
		t.Fatalf("both payment methods must survive: %v", settings["paymentMethods"])
	}
	if settings["guestCheckout"] != true || settings["priceFieldId"] != price || settings["currency"] != "KWD" ||
		settings["ordersListId"] != orders.List || settings["ordersBoardId"] != orders.ID || settings["decrementStock"] != true ||
		settings["termsUrl"] != "https://example.test/terms" || settings["billingIssuerBusinessID"] != "BIZ-FIXTURE" || settings["billingIssuerName"] != "Shop <issuer>" ||
		boardViewStateOf(board).defaultView("public") != "board-view-shop" {
		t.Fatalf("shop settings persistence: %v", board)
	}
	clearBilling := url.Values{
		"title": {"New catalog"}, "currency": {"KWD"}, "priceFieldId": {price},
		"billingIssuerName": {""}, "billingIssuerVATID": {""}, "billingIssuerAddress": {""},
	}
	if res, page = post(t, annClient, address, clearBilling); res.StatusCode != http.StatusOK && res.StatusCode != http.StatusSeeOther {
		t.Fatalf("clear invoicer details: %d %s", res.StatusCode, page)
	}
	res, page = get(t, annClient, address)
	if res.StatusCode != http.StatusOK || strings.Contains(page, "Shop &lt;issuer&gt;") ||
		strings.Contains(page, "VAT-FIXTURE") || strings.Contains(page, "Suite &lt;2&gt;") ||
		!strings.Contains(page, "Online checkout") {
		t.Fatalf("editor after clearing invoicer details: %d %s", res.StatusCode, page)
	}
	methods := shopPaymentMethods(settings)
	linkIndex, _ := shopMethod(methods, "link")
	entry := asM(methods[linkIndex])
	entry["enabled"] = false
	methods[linkIndex] = entry
	originalID := entry["id"]
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{
		"$set": bson.M{"shopSettings.paymentMethods": methods},
	}); err != nil {
		t.Fatal(err)
	}
	res, page = get(t, annClient, address)
	if res.StatusCode != http.StatusOK || !strings.Contains(page, "Online checkout") {
		t.Fatalf("disabled link missing from editor: %d", res.StatusCode)
	}
	clearBilling.Set("paymentLink", "https://pay.example.test/revised")
	clearBilling.Set("paymentLinkLabel", "Revised online checkout")
	if res, page = post(t, annClient, address, clearBilling); res.StatusCode != http.StatusOK && res.StatusCode != http.StatusSeeOther {
		t.Fatalf("edit disabled link: %d %s", res.StatusCode, page)
	}
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&board); err != nil {
		t.Fatal(err)
	}
	saved := shopPaymentMethods(asM(board["shopSettings"]))
	index, revised := shopEditableMethod(saved, "link")
	if len(saved) != len(methods) || index < 0 || revised["label"] != "Revised online checkout" ||
		revised["url"] != "https://pay.example.test/revised" || asM(saved[index])["id"] != originalID ||
		asM(saved[index])["enabled"] != false {
		t.Fatal("disabled payment link was not updated in place")
	}

	clearBilling.Set("paymentLinkEnabledPresent", "1")
	clearBilling.Set("paypalEnabledPresent", "1")
	clearBilling.Set("paypalUser", "TestSeller")
	clearBilling.Set("cashDetails", "Pay at pickup")
	clearBilling.Set("cashDetailsEnabledPresent", "1")
	for _, enabled := range []bool{true, false} {
		if enabled {
			clearBilling.Set("paymentLinkEnabled", "1")
			clearBilling.Set("paypalEnabled", "1")
			clearBilling.Set("cashDetailsEnabled", "1")
		} else {
			clearBilling.Del("paymentLinkEnabled")
			clearBilling.Del("paypalEnabled")
			clearBilling.Del("cashDetailsEnabled")
		}
		if res, page = post(t, annClient, address, clearBilling); res.StatusCode != http.StatusOK && res.StatusCode != http.StatusSeeOther {
			t.Fatalf("toggle payment link: %d %s", res.StatusCode, page)
		}
		if err := w.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&board); err != nil {
			t.Fatal(err)
		}
		index, _ := shopMethod(shopPaymentMethods(asM(board["shopSettings"])), "link")
		if (index >= 0) != enabled {
			t.Fatalf("payment link availability did not change to %v", enabled)
		}
		methods := shopPaymentMethods(asM(board["shopSettings"]))
		index, _ = shopMethod(methods, "paypal")
		_, paypal := shopEditableMethod(methods, "paypal")
		if (index >= 0) != enabled || paypal["user"] != "TestSeller" {
			t.Fatalf("PayPal.Me availability or recipient incorrect after setting enabled to %v", enabled)
		}
		index, _ = shopMethod(methods, "cash")
		_, cash := shopEditableMethod(methods, "cash")
		if (index >= 0) != enabled || cash["details"] != "Pay at pickup" {
			t.Fatalf("cash availability or instructions incorrect after setting enabled to %v", enabled)
		}

	}

	clearBilling.Set("sepaName", "Updated recipient")
	clearBilling.Set("sepaIBAN", "DE89 3704 0044 0532 0130 00")
	clearBilling.Set("sepaBIC", "COBADEFF")
	if res, page = post(t, annClient, address, clearBilling); res.StatusCode != http.StatusOK && res.StatusCode != http.StatusSeeOther {
		t.Fatalf("edit SEPA: %d %s", res.StatusCode, page)
	}
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&board); err != nil {
		t.Fatal(err)
	}
	methods = shopPaymentMethods(asM(board["shopSettings"]))
	index, sepa = shopMethod(methods, "sepa")
	if index < 0 || sepa["name"] != "Updated recipient" || sepa["iban"] != "DE89370400440532013000" ||
		asM(methods[index])["id"] != "sepa-fixture" {
		t.Fatal("SEPA update did not preserve the payment ID or normalize the IBAN")
	}
	clearBilling.Set("sepaIBAN", "DE89370400440532013002")
	if res, _ = post(t, annClient, address, clearBilling); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("accepted invalid IBAN checksum: %d", res.StatusCode)
	}
	clearBilling.Set("sepaIBAN", "DE89370400440532013000")
	clearBilling.Set("sepaName", "Invalid\tRecipient")
	if res, _ = post(t, annClient, address, clearBilling); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("accepted SEPA recipient containing a control character: %d", res.StatusCode)
	}
	clearBilling.Set("sepaName", "Updated recipient")
	clearBilling.Set("sepaBIC", "")
	if res, page = post(t, annClient, address, clearBilling); res.StatusCode != http.StatusOK && res.StatusCode != http.StatusSeeOther {
		t.Fatalf("save SEPA without a BIC: %d %s", res.StatusCode, page)
	}
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&board); err != nil {
		t.Fatal(err)
	}
	_, noBIC := shopMethod(shopPaymentMethods(asM(board["shopSettings"])), "sepa")
	if noBIC["bic"] != "" || noBIC["iban"] != "DE89370400440532013000" {
		t.Fatal("clearing the BIC did not preserve the SEPA method")
	}
	for _, field := range []string{"sepaName", "sepaIBAN", "sepaBIC"} {
		clearBilling.Set(field, "")
	}
	if res, page = post(t, annClient, address, clearBilling); res.StatusCode != http.StatusOK && res.StatusCode != http.StatusSeeOther {
		t.Fatalf("remove SEPA: %d %s", res.StatusCode, page)
	}
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&board); err != nil {
		t.Fatal(err)
	}
	remaining := shopPaymentMethods(asM(board["shopSettings"]))
	if index, _ := shopEditableMethod(remaining, "sepa"); index >= 0 || len(remaining) != len(methods)-1 {
		t.Fatal("clearing SEPA fields did not remove only the SEPA method")
	}
	if _, link := shopEditableMethod(remaining, "link"); link["url"] != "https://pay.example.test/revised" {
		t.Fatal("clearing SEPA fields changed the saved payment link")
	}
	clearBilling.Set("sepaName", "New recipient")
	clearBilling.Set("sepaIBAN", "de89 3704 0044 0532 0130 00")
	clearBilling.Set("sepaEnabledPresent", "1")
	clearBilling.Set("sepaEnabled", "1")
	if res, page = post(t, annClient, address, clearBilling); res.StatusCode != http.StatusOK && res.StatusCode != http.StatusSeeOther {
		t.Fatalf("add new SEPA method: %d %s", res.StatusCode, page)
	}
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&board); err != nil {
		t.Fatal(err)
	}
	added := shopPaymentMethods(asM(board["shopSettings"]))
	index, newSEPA := shopMethod(added, "sepa")
	if index < 0 || len(added) != len(remaining)+1 || newSEPA["name"] != "New recipient" ||
		newSEPA["iban"] != "DE89370400440532013000" || newSEPA["bic"] != "" {
		t.Fatal("new SEPA method did not become available to checkout")
	}
	if id := strOf(asM(added[index])["id"]); id == "" || id == "sepa-fixture" {
		t.Fatal("new SEPA method did not receive a fresh payment ID")
	}

}

func TestShopDestinationVisibility(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	token := login(t, w, "ann")
	source := newRESTBoard(t, w, token, "Shop source")
	target := newRESTBoard(t, w, token, "Shop orders")
	c := w.client(t)
	w.signIn(t, c, "ann", "pw")
	set := func(id string, settings bson.M) {
		t.Helper()
		if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": id},
			bson.M{"$set": bson.M{"shopSettings": settings}}); err != nil {
			t.Fatal(err)
		}
	}
	address := w.srv.URL + "/b/" + target.ID + "/visibility"
	set(source.ID, bson.M{"enabled": true, "ordersBoardId": target.ID, "ordersListId": target.List})
	for _, visibility := range []string{"public", "instance"} {
		if res, _ := post(t, c, address, url.Values{"visibility": {visibility}}); res.StatusCode != http.StatusConflict {
			t.Fatalf("configured destination became %s: %d", visibility, res.StatusCode)
		}
	}
	set(source.ID, bson.M{"enabled": false, "ordersBoardId": target.ID, "ordersListId": target.List})
	set(target.ID, bson.M{"enabled": true, "ordersListId": target.List})
	if res, _ := post(t, c, address, url.Values{"visibility": {"public"}}); res.StatusCode != http.StatusConflict {
		t.Fatalf("same-board destination became public: %d", res.StatusCode)
	}
	set(target.ID, bson.M{"enabled": false, "ordersListId": target.List})
	if res, _ := post(t, c, address, url.Values{"visibility": {"public"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("unused destination could not change visibility: %d", res.StatusCode)
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": target.ID},
		bson.M{"$set": bson.M{"permission": "private", "shopOrderPrivacy": true}}); err != nil {
		t.Fatal(err)
	}
	if res, _ := post(t, c, address, url.Values{"visibility": {"instance"}}); res.StatusCode != http.StatusConflict {
		t.Fatalf("previous order destination became visible after its shop closed: %d", res.StatusCode)
	}
}

func TestShopEditableMethodIncludesDisabledMethods(t *testing.T) {
	disabled := bson.M{"enabled": false, "method": bson.M{"type": "link", "label": "Disabled"}}
	enabled := bson.M{"enabled": true, "method": bson.M{"type": "link", "label": "Enabled"}}
	if index, method := shopEditableMethod(bson.A{disabled}, "link"); index != 0 || method["label"] != "Disabled" {
		t.Fatal("editor did not find the disabled payment method")
	}
	if index, _ := shopMethod(bson.A{disabled}, "link"); index != -1 {
		t.Fatal("checkout offered the disabled payment method")
	}
	if index, _ := shopEditableMethod(bson.A{disabled, enabled}, "link"); index != 1 {
		t.Fatal("editor did not prefer the active payment method")
	}
}
