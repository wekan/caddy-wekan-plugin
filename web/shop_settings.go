package web

import (
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func shopTerms(days, rate any) (shopPaymentTerms, bool) {
	t := shopPaymentTerms{Days: 14}
	if days != nil && days != "" {
		n, ok := shopNumber(days)
		if !ok || n < 0 || n > 365 || n != math.Trunc(n) {
			return t, false
		}
		t.Days = int(n)
	}
	if rate != nil && rate != "" {
		n, ok := shopNumber(rate)
		if !ok || n < 0 || n > 100 {
			return t, false
		}
		t.Rate = math.Round(n*100) / 100
	}
	return t, true
}

type shopOption struct {
	ID, Name string
	Selected bool
}

type shopFieldPicker struct {
	Key, Label string
	Types      []string
	Options    []shopOption
}

type shopOrderList struct {
	shopOption
	BoardID string
}

func (s *Server) shopOrderLists(r *http.Request, source *Board, u *User, settings bson.M) ([]shopOrderList, error) {
	ctx := r.Context()
	filter := bson.M{"permission": "private", "archived": bson.M{"$ne": true}, "deletedAt": nil}
	if !u.IsAdmin {
		filter["members.userId"] = eq(u.ID)
	}
	cursor, err := s.db.Collection("boards").Find(ctx, filter)
	if err != nil {
		return nil, err
	}
	var boards []Board
	if err := cursor.All(ctx, &boards); err != nil {
		return nil, err
	}
	orderBoard := strOf(settings["ordersBoardId"])
	if orderBoard == "" {
		orderBoard = source.ID
	}
	var out []shopOrderList
	for _, board := range boards {
		if !u.IsAdmin && !board.AdminOf(u.ID) {
			continue
		}
		lists, err := s.chartLists(ctx, board.ID)
		if err != nil {
			return nil, err
		}
		for _, list := range lists {
			out = append(out, shopOrderList{
				shopOption: shopOption{list.ID, board.Title + " / " + list.Title, orderBoard == board.ID && settings["ordersListId"] == list.ID},
				BoardID:    board.ID,
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func shopTermsURL(terms string) string {
	link, err := url.ParseRequestURI(terms)
	if err != nil || link.Hostname() == "" || link.User != nil ||
		(link.Scheme != "https" && link.Scheme != "http") || utf16Len(terms) > 2000 {
		return ""
	}
	return terms
}

func (s *Server) shopSettingsPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil || !(u.IsAdmin || b.AdminOf(u.ID)) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	doc := s.boardDoc(r, b)
	settings := asM(doc["shopSettings"])
	if settings == nil {
		settings = bson.M{}
	}
	pickers := []shopFieldPicker{
		{Key: "priceFieldId", Label: msg("shop-price-field"), Types: []string{"number", "currency", "text"}},
		{Key: "skuFieldId", Label: msg("shop-sku-field"), Types: []string{"number", "text", "stringtemplate"}},
		{Key: "stockFieldId", Label: msg("shop-stock-field"), Types: []string{"number"}},
	}
	for _, def := range s.findDocs(r.Context(), "customFields", bson.M{"boardIds": eq(b.ID)}) {
		id, name, kind := strOf(def["_id"]), strOf(def["name"]), strOf(def["type"])
		if !validID(id) || def["adminOnly"] == true {
			continue
		}
		for i := range pickers {
			if slices.Contains(pickers[i].Types, kind) {
				pickers[i].Options = append(pickers[i].Options, shopOption{id, name, settings[pickers[i].Key] == id})
			}
		}
	}
	lists, err := s.chartLists(r.Context(), b.ID)
	if err != nil {
		http.Error(w, "Could not load lists", http.StatusInternalServerError)
		return
	}
	var listOptions, labelOptions []shopOption
	saleLists := stringsOf(settings["saleListIds"])
	for _, list := range lists {
		if list.ID != settings["ordersListId"] {
			listOptions = append(listOptions, shopOption{list.ID, list.Title, slices.Contains(saleLists, list.ID)})
		}
	}
	categories := stringsOf(settings["categoryLabelIds"])
	for _, label := range b.Labels {
		name := label.Name
		if name == "" {
			name = label.Color
		}
		labelOptions = append(labelOptions, shopOption{label.ID, name, slices.Contains(categories, label.ID)})
	}
	orderLists, err := s.shopOrderLists(r, b, u, settings)
	if err != nil {
		http.Error(w, "Could not load private order lists", http.StatusInternalServerError)
		return
	}
	linkIndex, linkMethod := shopEditableMethod(shopPaymentMethods(settings), "link")
	linkEnabled := linkIndex < 0 || asM(shopPaymentMethods(settings)[linkIndex])["enabled"] != false
	var manual []map[string]any
	for _, option := range shopManualMethods {
		index, stored := shopEditableMethod(shopPaymentMethods(settings), option.Kind)
		manual = append(manual, map[string]any{"Label": option.Label, "Field": option.Field,
			"Enabled": index < 0 || asM(shopPaymentMethods(settings)[index])["enabled"] != false,
			"Name":    strOf(stored["name"]), "OtherLabel": strOf(stored["label"]), "Details": strOf(stored["details"])})
	}
	wallets := []map[string]any{}
	walletEnabled := map[string]bool{}
	for _, spec := range shopWalletKinds {
		index, method := shopEditableMethod(shopPaymentMethods(settings), spec.Kind)
		walletEnabled[spec.Kind] = index < 0 || asM(shopPaymentMethods(settings)[index])["enabled"] != false
		wallets = append(wallets, map[string]any{"Kind": spec.Kind, "Label": spec.Label, "Enabled": walletEnabled[spec.Kind], "Address": strOf(method["address"])})
	}
	fikIndex, fik := shopEditableMethod(shopPaymentMethods(settings), "dk-fik")
	fikEnabled := fikIndex < 0 || asM(shopPaymentMethods(settings)[fikIndex])["enabled"] != false
	mnbIndex, mnb := shopEditableMethod(shopPaymentMethods(settings), "mnb")
	mnbEnabled := mnbIndex < 0 || asM(shopPaymentMethods(settings)[mnbIndex])["enabled"] != false
	ipsIndex, ips := shopEditableMethod(shopPaymentMethods(settings), "ips")
	ipsEnabled := ipsIndex < 0 || asM(shopPaymentMethods(settings)[ipsIndex])["enabled"] != false
	spaydIndex, spayd := shopEditableMethod(shopPaymentMethods(settings), "spayd")
	spaydEnabled := spaydIndex < 0 || asM(shopPaymentMethods(settings)[spaydIndex])["enabled"] != false
	zbpIndex, zbp := shopEditableMethod(shopPaymentMethods(settings), "zbp")
	zbpEnabled := zbpIndex < 0 || asM(shopPaymentMethods(settings)[zbpIndex])["enabled"] != false
	vietIndex, viet := shopEditableMethod(shopPaymentMethods(settings), "vietqr")
	vietEnabled := vietIndex < 0 || asM(shopPaymentMethods(settings)[vietIndex])["enabled"] != false
	fpsIndex, fps := shopEditableMethod(shopPaymentMethods(settings), "fps")
	fpsEnabled := fpsIndex < 0 || asM(shopPaymentMethods(settings)[fpsIndex])["enabled"] != false
	promptIndex, prompt := shopEditableMethod(shopPaymentMethods(settings), "promptpay")
	promptEnabled := promptIndex < 0 || asM(shopPaymentMethods(settings)[promptIndex])["enabled"] != false
	payNowIndex, payNow := shopEditableMethod(shopPaymentMethods(settings), "paynow")
	payNowEnabled := payNowIndex < 0 || asM(shopPaymentMethods(settings)[payNowIndex])["enabled"] != false
	pixIndex, pix := shopEditableMethod(shopPaymentMethods(settings), "pix")
	pixEnabled := pixIndex < 0 || asM(shopPaymentMethods(settings)[pixIndex])["enabled"] != false
	swissIndex, swiss := shopEditableMethod(shopPaymentMethods(settings), "swiss-qr")
	if swiss == nil {
		swiss = bson.M{}
	}
	swissEnabled := swissIndex < 0 || asM(shopPaymentMethods(settings)[swissIndex])["enabled"] != false
	upiIndex, upi := shopEditableMethod(shopPaymentMethods(settings), "upi")
	upiEnabled := upiIndex < 0 || asM(shopPaymentMethods(settings)[upiIndex])["enabled"] != false
	fiBankIndex, fiBank := shopEditableMethod(shopPaymentMethods(settings), "fi-bank")
	fiBankEnabled := fiBankIndex < 0 || asM(shopPaymentMethods(settings)[fiBankIndex])["enabled"] != false
	sepaIndex, sepa := shopEditableMethod(shopPaymentMethods(settings), "sepa")
	sepaEnabled := sepaIndex < 0 || asM(shopPaymentMethods(settings)[sepaIndex])["enabled"] != false
	swishIndex, swish := shopEditableMethod(shopPaymentMethods(settings), "swish")
	swishEnabled := swishIndex < 0 || asM(shopPaymentMethods(settings)[swishIndex])["enabled"] != false
	paypalIndex, paypal := shopEditableMethod(shopPaymentMethods(settings), "paypal")
	paypalEnabled := paypalIndex < 0 || asM(shopPaymentMethods(settings)[paypalIndex])["enabled"] != false
	reference := strOf(settings["referenceType"])
	if reference == "" {
		reference = "rf"
	}
	var references []shopOption
	for _, option := range []struct{ ID, Label string }{
		{"rf", msg("billing-reference-rf")}, {"fi", msg("billing-reference-fi")}, {"be", msg("billing-reference-be")},
		{"no", msg("billing-reference-no")}, {"se", msg("billing-reference-se")}, {"none", msg("billing-reference-none")},
	} {
		references = append(references, shopOption{option.ID, option.Label, option.ID == reference})
	}
	termsForForm, _ := shopTerms(settings["paymentTermsDays"], settings["penaltyInterestPercent"])
	st := boardViewStateOf(doc)
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Invalid Shop settings", http.StatusBadRequest)
			return
		}
		title := strings.TrimSpace(r.PostForm.Get("title"))
		intro := strings.TrimSpace(r.PostForm.Get("intro"))
		currency := strings.ToUpper(strings.TrimSpace(r.PostForm.Get("currency")))
		if utf16Len(title) > 200 || utf16Len(intro) > 5000 || !shopCurrency.MatchString(currency) {
			http.Error(w, "Invalid Shop title, introduction or currency", http.StatusBadRequest)
			return
		}
		set := bson.M{"shopSettings.title": title, "shopSettings.intro": intro,
			"shopSettings.currency": currency, "shopSettings.enabled": r.PostForm.Get("enabled") == "1"}
		valid := func(options []shopOption, id string) bool {
			return slices.ContainsFunc(options, func(option shopOption) bool { return option.ID == id })
		}
		for _, picker := range pickers {
			id := r.PostForm.Get(picker.Key)
			if id != "" && !valid(picker.Options, id) {
				http.Error(w, "Invalid Shop custom field", http.StatusBadRequest)
				return
			}
			set["shopSettings."+picker.Key] = id
		}
		for key, options := range map[string][]shopOption{"saleListIds": listOptions, "categoryLabelIds": labelOptions} {
			ids := make([]string, 0)
			for _, id := range r.PostForm[key] {
				if !valid(options, id) {
					http.Error(w, "Invalid Shop list or category", http.StatusBadRequest)
					return
				}
				if !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
			set["shopSettings."+key] = ids
		}
		if r.PostForm.Has("ordersListId") {
			orderList, orderBoard := r.PostForm.Get("ordersListId"), ""
			if orderList != "" {
				for _, option := range orderLists {
					if option.ID == orderList {
						orderBoard = option.BoardID
						break
					}
				}
				if orderBoard == "" {
					http.Error(w, "Invalid private Shop order list", http.StatusBadRequest)
					return
				}
			}
			if orderBoard == b.ID && slices.Contains(set["shopSettings.saleListIds"].([]string), orderList) {
				http.Error(w, "The order list cannot also be on sale", http.StatusBadRequest)
				return
			}
			terms := strings.TrimSpace(r.PostForm.Get("termsUrl"))
			if terms != "" && shopTermsURL(terms) == "" {
				http.Error(w, "Invalid Shop terms URL", http.StatusBadRequest)
				return
			}
			set["shopSettings.ordersListId"], set["shopSettings.ordersBoardId"] = orderList, orderBoard
			set["shopSettings.termsUrl"] = terms
			set["shopSettings.guestCheckout"] = r.PostForm.Get("guestCheckout") == "1"
			set["shopSettings.decrementStock"] = r.PostForm.Get("decrementStock") == "1"
			set["shopSettings.confirmationEmail"] = r.PostForm.Get("confirmationEmail") == "1"
		}
		for _, field := range issuerContactFields {
			if !r.PostForm.Has(field.Key) {
				continue
			}
			value, valid := issuerContactValue(field.Key, r.PostForm.Get(field.Key), field.Limit)
			if !valid {
				http.Error(w, "Invalid Shop issuer contact", http.StatusBadRequest)
				return
			}
			set["shopSettings."+field.Key] = value
		}
		if r.PostForm.Has("billingIssuerName") {
			name, valid := shopContactField(r.PostForm.Get("billingIssuerName"), 200, false)
			if !valid {
				http.Error(w, "Invalid Shop invoicer name", http.StatusBadRequest)
				return
			}
			set["shopSettings.billingIssuerName"] = name
		}
		if r.PostForm.Has("billingIssuerBusinessID") {
			id, valid := shopContactField(r.PostForm.Get("billingIssuerBusinessID"), 50, false)
			if !valid {
				http.Error(w, "Invalid Shop invoicer business ID", http.StatusBadRequest)
				return
			}
			set["shopSettings.billingIssuerBusinessID"] = id
		}
		if r.PostForm.Has("billingIssuerVATID") {
			id, valid := shopContactField(r.PostForm.Get("billingIssuerVATID"), 100, false)
			if !valid {
				http.Error(w, "Invalid Shop invoicer VAT ID", http.StatusBadRequest)
				return
			}
			set["shopSettings.billingIssuerVATID"] = id
		}
		if r.PostForm.Has("billingIssuerAddress") {
			address, valid := shopContactField(r.PostForm.Get("billingIssuerAddress"), 500, true)
			if !valid {
				http.Error(w, "Invalid Shop invoicer address", http.StatusBadRequest)
				return
			}
			set["shopSettings.billingIssuerAddress"] = address
		}
		if r.PostForm.Has("billingFooter") {
			footer, valid := shopContactField(r.PostForm.Get("billingFooter"), 1000, true)
			if !valid {
				http.Error(w, "Invalid Shop receipt footer", http.StatusBadRequest)
				return
			}
			set["shopSettings.billingFooter"] = footer
		}
		terms, validTerms := shopTerms(r.PostForm.Get("paymentTermsDays"), r.PostForm.Get("penaltyInterestPercent"))
		if !validTerms {
			http.Error(w, "Invalid payment terms", http.StatusBadRequest)
			return
		}
		if r.PostForm.Has("paymentTermsDays") {
			set["shopSettings.paymentTermsDays"] = terms.Days
		}
		if r.PostForm.Has("penaltyInterestPercent") {
			set["shopSettings.penaltyInterestPercent"] = terms.Rate
		}
		if r.PostForm.Has("reverseChargePresent") || r.PostForm.Has("reverseCharge") {
			if r.PostForm.Has("reverseCharge") && r.PostForm.Get("reverseCharge") != "1" {
				http.Error(w, "Invalid reverse charge setting", http.StatusBadRequest)
				return
			}
			set["shopSettings.reverseCharge"] = r.PostForm.Get("reverseCharge") == "1"
		}
		if r.PostForm.Has("vatPercent") {
			rate, ok := shopNumber(r.PostForm.Get("vatPercent"))
			if !ok || rate < 0 || rate > 100 {
				http.Error(w, "Invalid Shop VAT rate", http.StatusBadRequest)
				return
			}
			set["shopSettings.vatPercent"] = math.Round(rate*100) / 100
			set["shopSettings.pricesIncludeVat"] = r.PostForm.Get("pricesIncludeVat") == "1"
		}
		if r.PostForm.Has("paymentLink") {
			link := strings.TrimSpace(r.PostForm.Get("paymentLink"))
			label := strOf(linkMethod["label"])
			if r.PostForm.Has("paymentLinkLabel") {
				var valid bool
				label, valid = shopContactField(r.PostForm.Get("paymentLinkLabel"), 200, false)
				if !valid {
					http.Error(w, "Invalid Shop payment label", http.StatusBadRequest)
					return
				}
			}
			if link != "" && shopPaymentURL(link, "1", "EUR", "order") == "" {
				http.Error(w, "Invalid Shop payment link", http.StatusBadRequest)
				return
			}
			if r.PostForm.Has("paymentLinkEnabledPresent") {
				linkEnabled = r.PostForm.Get("paymentLinkEnabled") == "1"
			}
			methods := slices.Clone(shopPaymentMethods(settings))
			if linkIndex >= 0 {
				if link == "" {
					methods = slices.Delete(methods, linkIndex, linkIndex+1)
				} else {
					entry := asM(methods[linkIndex])
					entry["method"] = bson.M{"type": "link", "url": link, "label": label}
					entry["enabled"] = linkEnabled
					methods[linkIndex] = entry
				}
			} else if link != "" {
				if len(methods) >= 20 {
					http.Error(w, "Too many Shop payment methods", http.StatusBadRequest)
					return
				}
				methods = append(methods, bson.M{"id": randomID(), "enabled": linkEnabled,
					"method": bson.M{"type": "link", "url": link, "label": label}})
			}
			set["shopSettings.paymentMethods"] = methods
		}
		for _, option := range shopManualMethods {
			if !r.PostForm.Has(option.Field) {
				continue
			}
			name, validName := "", true
			if option.Kind == "bank-transfer" {
				name, validName = shopContactField(r.PostForm.Get("bankName"), 200, false)
			}
			label, validLabel := "", true
			if option.Kind == "other" {
				label, validLabel = shopContactField(r.PostForm.Get("otherLabel"), 200, false)
			}
			details, validDetails := shopContactField(r.PostForm.Get(option.Field), 2000, true)
			if !validName || !validLabel || !validDetails ||
				(option.Kind == "bank-transfer" && (name == "") != (details == "")) ||
				(option.Kind == "other" && (label == "") != (details == "")) {
				http.Error(w, "Invalid Shop payment instructions", http.StatusBadRequest)
				return
			}
			methods, updated := set["shopSettings.paymentMethods"].(bson.A)
			if !updated {
				methods = slices.Clone(shopPaymentMethods(settings))
			}
			index, _ := shopEditableMethod(methods, option.Kind)
			enabled := index < 0 || asM(methods[index])["enabled"] != false
			if r.PostForm.Has(option.Field + "EnabledPresent") {
				enabled = r.PostForm.Get(option.Field+"Enabled") == "1"
			}
			method := bson.M{"type": option.Kind, "details": details}
			if option.Kind == "bank-transfer" {
				method["name"] = name
			}
			if option.Kind == "other" {
				method["label"] = label
			}
			switch {
			case details == "" && index >= 0:
				methods = slices.Delete(methods, index, index+1)
			case details != "" && index >= 0:
				entry := asM(methods[index])
				entry["method"] = method
				entry["enabled"] = enabled
				methods[index] = entry
			case details != "":
				if len(methods) >= 20 {
					http.Error(w, "Too many Shop payment methods", http.StatusBadRequest)
					return
				}
				methods = append(methods, bson.M{"id": randomID(), "enabled": enabled,
					"method": method})
			}
			set["shopSettings.paymentMethods"] = methods
		}
		if r.PostForm.Has("paypalUser") {
			name := strings.TrimSpace(r.PostForm.Get("paypalUser"))
			if name != "" && !shopPayPalName.MatchString(name) {
				http.Error(w, "Invalid PayPal.Me name", http.StatusBadRequest)
				return
			}
			methods, updated := set["shopSettings.paymentMethods"].(bson.A)
			if !updated {
				methods = slices.Clone(shopPaymentMethods(settings))
			}
			index, _ := shopEditableMethod(methods, "paypal")
			if r.PostForm.Has("paypalEnabledPresent") {
				paypalEnabled = r.PostForm.Get("paypalEnabled") == "1"
			}
			switch {
			case name == "" && index >= 0:
				methods = slices.Delete(methods, index, index+1)
			case name != "" && index >= 0:
				entry := asM(methods[index])
				entry["method"] = bson.M{"type": "paypal", "user": name}
				entry["enabled"] = paypalEnabled
				methods[index] = entry
			case name != "":
				if len(methods) >= 20 {
					http.Error(w, "Too many Shop payment methods", http.StatusBadRequest)
					return
				}
				methods = append(methods, bson.M{"id": randomID(), "enabled": paypalEnabled,
					"method": bson.M{"type": "paypal", "user": name}})
			}
			set["shopSettings.paymentMethods"] = methods
		}
		if r.PostForm.Has("swishPayee") {
			name := strings.TrimSpace(r.PostForm.Get("swishPayee"))
			if name != "" {
				name = shopSwishNumber(name)
				if name == "" {
					http.Error(w, "Invalid Swish number", http.StatusBadRequest)
					return
				}
			}
			methods, updated := set["shopSettings.paymentMethods"].(bson.A)
			if !updated {
				methods = slices.Clone(shopPaymentMethods(settings))
			}
			index, _ := shopEditableMethod(methods, "swish")
			if r.PostForm.Has("swishEnabledPresent") {
				swishEnabled = r.PostForm.Get("swishEnabled") == "1"
			}
			switch {
			case name == "" && index >= 0:
				methods = slices.Delete(methods, index, index+1)
			case name != "" && index >= 0:
				entry := asM(methods[index])
				entry["method"] = bson.M{"type": "swish", "payee": name}
				entry["enabled"] = swishEnabled
				methods[index] = entry
			case name != "":
				if len(methods) >= 20 {
					http.Error(w, "Too many Shop payment methods", http.StatusBadRequest)
					return
				}
				methods = append(methods, bson.M{"id": randomID(), "enabled": swishEnabled,
					"method": bson.M{"type": "swish", "payee": name}})
			}
			set["shopSettings.paymentMethods"] = methods
		}
		for _, option := range []struct {
			kind, field, key string
			enabled          bool
		}{
			{"promptpay", "promptpayTarget", "target", promptEnabled},
			{"bitcoin", "bitcoinAddress", "address", walletEnabled["bitcoin"]},
			{"ethereum", "ethereumAddress", "address", walletEnabled["ethereum"]},
			{"litecoin", "litecoinAddress", "address", walletEnabled["litecoin"]},
			{"dk-fik", "fikCreditor", "creditor", fikEnabled},
			{"mnb", "mnbIBAN", "iban", mnbEnabled},
			{"ips", "ipsAccount", "account", ipsEnabled},
			{"spayd", "spaydIBAN", "iban", spaydEnabled},
			{"zbp", "zbpAccount", "account", zbpEnabled},
			{"vietqr", "vietqrAccount", "account", vietEnabled},
			{"fps", "fpsProxy", "proxy", fpsEnabled},
			{"paynow", "paynowProxy", "proxy", payNowEnabled},
		} {
			if !r.PostForm.Has(option.field) {
				continue
			}
			enabled := option.enabled
			limit := 32
			if option.key == "address" {
				limit = 91
			}
			if option.kind == "mnb" || option.kind == "spayd" || option.kind == "zbp" {
				limit = 42
			}
			if option.kind == "fps" {
				limit = 64
			}
			value, valid := shopContactField(r.PostForm.Get(option.field), limit, false)
			method := bson.M{"type": option.kind, option.key: value}
			remove := value == ""
			switch option.kind {
			case "bitcoin", "ethereum", "litecoin":
				valid = valid && (remove || (shopWallet{option.kind, value}).link("", "", "", "") != "")
			case "dk-fik":
				valid = valid && (remove || (len(value) == 8 && shopDigits.MatchString(value)))
			case "mnb":
				iban := normalizeShopBankCode(value)
				bic := normalizeShopBankCode(r.PostForm.Get("mnbBIC"))
				name, ok := shopContactField(r.PostForm.Get("mnbName"), 70, false)
				method["iban"], method["bic"], method["name"] = iban, bic, name
				remove = iban == "" && bic == "" && name == ""
				valid = valid && ok && (remove || shopMNB(iban, bic, name, "1.00", "20000101", "") != "")
			case "ips":
				name, ok := shopContactField(r.PostForm.Get("ipsName"), 70, false)
				method["account"], method["name"] = shopIPSAccount(value), name
				remove = remove && name == ""
				valid = valid && ok && (remove || shopIPS(value, name, "1.00", "", "") != "")
			case "spayd":
				iban := normalizeShopBankCode(value)
				bic := normalizeShopBankCode(r.PostForm.Get("spaydBIC"))
				method["iban"], method["bic"] = iban, bic
				remove = iban == "" && bic == ""
				valid = valid && (remove || shopPlatba(iban, bic, "1.00", "", "") != "")
			case "zbp":
				name, ok := shopContactField(r.PostForm.Get("zbpName"), 20, false)
				nip, okNIP := shopContactField(r.PostForm.Get("zbpNIP"), 16, false)
				method["account"], method["name"], method["nip"] = normalizeShopBankCode(value), name, nip
				remove = remove && name == "" && nip == ""
				valid = valid && ok && okNIP && (remove || shopZBP(value, name, nip, "1.00", "") != "")
			case "vietqr":
				bin, ok := shopContactField(r.PostForm.Get("vietqrBIN"), 6, false)
				method["bin"] = bin
				remove = remove && bin == ""
				valid = valid && ok && (remove || shopVietQR(bin, value, "1", "") != "")
			case "fps":
				name, ok := shopContactField(r.PostForm.Get("fpsName"), 25, false)
				method["name"] = name
				remove = remove && name == ""
				valid = valid && ok && (remove || shopFPS(value, name, "1.00", "") != "")
			case "paynow":
				name, ok := shopContactField(r.PostForm.Get("paynowName"), 25, false)
				method["name"] = name
				remove = remove && name == ""
				valid = valid && ok && (remove || shopPayNow(value, name, "1.00", "") != "")
			case "promptpay":
				valid = valid && (remove || shopPromptPay(value, "1.00") != "")
			}
			if !valid {
				http.Error(w, "Invalid Shop payment details", http.StatusBadRequest)
				return
			}
			methods, updated := set["shopSettings.paymentMethods"].(bson.A)
			if !updated {
				methods = slices.Clone(shopPaymentMethods(settings))
			}
			index, _ := shopEditableMethod(methods, option.kind)
			if r.PostForm.Has(option.kind + "EnabledPresent") {
				enabled = r.PostForm.Get(option.kind+"Enabled") == "1"
			}
			switch {
			case remove && index >= 0:
				methods = slices.Delete(methods, index, index+1)
			case !remove && index >= 0:
				entry := asM(methods[index])
				entry["method"], entry["enabled"] = method, enabled
				methods[index] = entry
			case !remove:
				if len(methods) >= 20 {
					http.Error(w, "Too many Shop payment methods", http.StatusBadRequest)
					return
				}
				methods = append(methods, bson.M{"id": randomID(), "enabled": enabled, "method": method})
			}
			set["shopSettings.paymentMethods"] = methods
		}
		if r.PostForm.Has("pixKey") {
			name, valid := shopContactField(r.PostForm.Get("pixName"), 25, false)
			city, validCity := shopContactField(r.PostForm.Get("pixCity"), 15, false)
			key := strings.TrimSpace(r.PostForm.Get("pixKey"))
			remove := name == "" && city == "" && key == ""
			method := bson.M{"type": "pix", "name": name, "key": key, "city": city}
			if !valid || !validCity || (!remove && shopPixPayload(method, "", "") == "") {
				http.Error(w, "Invalid Pix payment details", http.StatusBadRequest)
				return
			}
			methods, updated := set["shopSettings.paymentMethods"].(bson.A)
			if !updated {
				methods = slices.Clone(shopPaymentMethods(settings))
			}
			index, _ := shopEditableMethod(methods, "pix")
			if r.PostForm.Has("pixEnabledPresent") {
				pixEnabled = r.PostForm.Get("pixEnabled") == "1"
			}
			switch {
			case remove && index >= 0:
				methods = slices.Delete(methods, index, index+1)
			case !remove && index >= 0:
				entry := asM(methods[index])
				entry["method"], entry["enabled"] = method, pixEnabled
				methods[index] = entry
			case !remove:
				if len(methods) >= 20 {
					http.Error(w, "Too many Shop payment methods", http.StatusBadRequest)
					return
				}
				methods = append(methods, bson.M{"id": randomID(), "enabled": pixEnabled, "method": method})
			}
			set["shopSettings.paymentMethods"] = methods
		}
		if r.PostForm.Has("swissIBAN") {
			method := bson.M{"type": "swiss-qr", "iban": normalizeShopBankCode(r.PostForm.Get("swissIBAN"))}
			remove := method["iban"] == ""
			for _, field := range shopSwissFields {
				value := strings.TrimSpace(r.PostForm.Get(field.Input))
				if field.Key == "country" {
					value = strings.ToUpper(value)
				}
				method[field.Key] = value
				remove = remove && value == ""
			}
			if !remove && shopSwissCreditor(method, "CHF") == nil {
				http.Error(w, "Invalid Swiss payment details", http.StatusBadRequest)
				return
			}
			methods, updated := set["shopSettings.paymentMethods"].(bson.A)
			if !updated {
				methods = slices.Clone(shopPaymentMethods(settings))
			}
			index, _ := shopEditableMethod(methods, "swiss-qr")
			if r.PostForm.Has("swissEnabledPresent") {
				swissEnabled = r.PostForm.Get("swissEnabled") == "1"
			}
			switch {
			case remove && index >= 0:
				methods = slices.Delete(methods, index, index+1)
			case !remove && index >= 0:
				entry := asM(methods[index])
				entry["method"], entry["enabled"] = method, swissEnabled
				methods[index] = entry
			case !remove:
				if len(methods) >= 20 {
					http.Error(w, "Too many Shop payment methods", http.StatusBadRequest)
					return
				}
				methods = append(methods, bson.M{"id": randomID(), "enabled": swissEnabled, "method": method})
			}
			set["shopSettings.paymentMethods"] = methods
		}
		if r.PostForm.Has("upiVPA") {
			name, valid := shopContactField(r.PostForm.Get("upiName"), 99, false)
			vpa := strings.TrimSpace(r.PostForm.Get("upiVPA"))
			remove := name == "" && vpa == ""
			if !valid || (!remove && (name == "" || !shopUPIAddress.MatchString(vpa))) {
				http.Error(w, "Invalid UPI payment details", http.StatusBadRequest)
				return
			}
			method := bson.M{"type": "upi", "name": name, "vpa": vpa}
			methods, updated := set["shopSettings.paymentMethods"].(bson.A)
			if !updated {
				methods = slices.Clone(shopPaymentMethods(settings))
			}
			index, _ := shopEditableMethod(methods, "upi")
			if r.PostForm.Has("upiEnabledPresent") {
				upiEnabled = r.PostForm.Get("upiEnabled") == "1"
			}
			switch {
			case remove && index >= 0:
				methods = slices.Delete(methods, index, index+1)
			case !remove && index >= 0:
				entry := asM(methods[index])
				entry["method"], entry["enabled"] = method, upiEnabled
				methods[index] = entry
			case !remove:
				if len(methods) >= 20 {
					http.Error(w, "Too many Shop payment methods", http.StatusBadRequest)
					return
				}
				methods = append(methods, bson.M{"id": randomID(), "enabled": upiEnabled, "method": method})
			}
			set["shopSettings.paymentMethods"] = methods
		}
		if r.PostForm.Has("fiBankIBAN") {
			name, valid := shopContactField(r.PostForm.Get("fiBankName"), 70, false)
			iban := normalizeShopBankCode(r.PostForm.Get("fiBankIBAN"))
			bic := normalizeShopBankCode(r.PostForm.Get("fiBankBIC"))
			remove := name == "" && iban == "" && bic == ""
			method := bson.M{"type": "fi-bank", "name": name, "iban": iban, "bic": bic}
			// Reserve room for the maximum amount and the full checkout order ID.
			if !valid || (!remove && !shopFinnishIBAN(iban)) || (!remove && shopSEPAPayload(method, "999999999.99", "EUR", strings.Repeat("0", 32), "") == "") {
				http.Error(w, "Invalid Finnish bank payment details", http.StatusBadRequest)
				return
			}
			methods, updated := set["shopSettings.paymentMethods"].(bson.A)
			if !updated {
				methods = slices.Clone(shopPaymentMethods(settings))
			}
			index, _ := shopEditableMethod(methods, "fi-bank")
			if r.PostForm.Has("fiBankEnabledPresent") {
				fiBankEnabled = r.PostForm.Get("fiBankEnabled") == "1"
			}
			switch {
			case remove && index >= 0:
				methods = slices.Delete(methods, index, index+1)
			case !remove && index >= 0:
				entry := asM(methods[index])
				entry["method"], entry["enabled"] = method, fiBankEnabled
				methods[index] = entry
			case !remove:
				if len(methods) >= 20 {
					http.Error(w, "Too many Shop payment methods", http.StatusBadRequest)
					return
				}
				methods = append(methods, bson.M{"id": randomID(), "enabled": fiBankEnabled, "method": method})
			}
			set["shopSettings.paymentMethods"] = methods
		}

		if r.PostForm.Has("sepaIBAN") {
			name, valid := shopContactField(r.PostForm.Get("sepaName"), 70, false)
			iban := normalizeShopBankCode(r.PostForm.Get("sepaIBAN"))
			bic := normalizeShopBankCode(r.PostForm.Get("sepaBIC"))
			remove := name == "" && iban == "" && bic == ""
			method := bson.M{"type": "sepa", "name": name, "iban": iban, "bic": bic}
			// Reserve room for the maximum amount and the full checkout order ID.
			if !valid || (!remove && shopSEPAPayload(method, "999999999.99", "EUR", strings.Repeat("0", 32), "") == "") {
				http.Error(w, "Invalid SEPA payment details", http.StatusBadRequest)
				return
			}
			methods, updated := set["shopSettings.paymentMethods"].(bson.A)
			if !updated {
				methods = slices.Clone(shopPaymentMethods(settings))
			}
			index, _ := shopEditableMethod(methods, "sepa")
			if r.PostForm.Has("sepaEnabledPresent") {
				sepaEnabled = r.PostForm.Get("sepaEnabled") == "1"
			}
			switch {
			case remove && index >= 0:
				methods = slices.Delete(methods, index, index+1)
			case !remove && index >= 0:
				entry := asM(methods[index])
				entry["method"], entry["enabled"] = method, sepaEnabled
				methods[index] = entry
			case !remove:
				if len(methods) >= 20 {
					http.Error(w, "Too many Shop payment methods", http.StatusBadRequest)
					return
				}
				methods = append(methods, bson.M{"id": randomID(), "enabled": sepaEnabled, "method": method})
			}
			set["shopSettings.paymentMethods"] = methods
		}
		if r.PostForm.Has("referenceType") {
			id := r.PostForm.Get("referenceType")
			if !valid(references, id) {
				http.Error(w, "Invalid Shop reference type", http.StatusBadRequest)
				return
			}
			set["shopSettings.referenceType"] = id
		}
		filter := bson.M{"_id": eq(b.ID)}
		if r.PostForm.Get("publicDefault") == "1" {
			set["defaultPublicBoardView"] = "board-view-shop"
			set["boardViewSettings.board-view-shop.showOnPublic"] = true
		} else if st.defaultView("public") == "board-view-shop" {
			filter["defaultPublicBoardView"] = "board-view-shop"
			set["defaultPublicBoardView"] = "board-view-swimlanes"
			set["boardViewSettings.board-view-swimlanes.showOnPublic"] = true
		}
		set["shopSettings.updatedBy"] = u.ID
		result, err := s.db.Collection("boards").UpdateOne(r.Context(), filter, bson.M{"$set": set})
		if err != nil {
			http.Error(w, "Could not save Shop settings", http.StatusInternalServerError)
			return
		}
		if result.MatchedCount != 1 {
			http.Error(w, "Board settings changed", http.StatusConflict)
			return
		}
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		http.Redirect(w, r, shopLocation(b, "", ""), http.StatusSeeOther)
		return
	}
	currency := strOf(settings["currency"])
	if currency == "" {
		currency = "EUR"
	}
	s.render(w, r, "shop_settings", http.StatusOK, map[string]any{
		"Title": b.Title, "Board": b, "User": u, "Settings": settings, "Currency": currency,
		"Pickers": pickers, "Lists": listOptions, "Labels": labelOptions, "OrderLists": orderLists,
		"ConfirmationEmail": settings["confirmationEmail"] != false,
		"Wallets":           wallets, "ManualMethods": manual,
		"FiBankName": strOf(fiBank["name"]), "FiBankIBAN": strOf(fiBank["iban"]), "FiBankBIC": strOf(fiBank["bic"]), "FiBankEnabled": fiBankEnabled,
		"SEPAName": strOf(sepa["name"]), "SEPAIBAN": strOf(sepa["iban"]), "SEPABIC": strOf(sepa["bic"]), "SEPAEnabled": sepaEnabled,
		"FikCreditor": strOf(fik["creditor"]), "FikEnabled": fikEnabled,
		"MnbIBAN": strOf(mnb["iban"]), "MnbBIC": strOf(mnb["bic"]), "MnbName": strOf(mnb["name"]), "MnbEnabled": mnbEnabled,
		"IpsAccount": strOf(ips["account"]), "IpsName": strOf(ips["name"]), "IpsEnabled": ipsEnabled,
		"SpaydIBAN": strOf(spayd["iban"]), "SpaydBIC": strOf(spayd["bic"]), "SpaydEnabled": spaydEnabled,
		"ZbpAccount": strOf(zbp["account"]), "ZbpName": strOf(zbp["name"]), "ZbpNIP": strOf(zbp["nip"]), "ZbpEnabled": zbpEnabled,
		"VietBIN": strOf(viet["bin"]), "VietAccount": strOf(viet["account"]), "VietEnabled": vietEnabled,
		"FPSProxy": strOf(fps["proxy"]), "FPSName": strOf(fps["name"]), "FPSEnabled": fpsEnabled,
		"PromptTarget": strOf(prompt["target"]), "PromptEnabled": promptEnabled, "PayNowProxy": strOf(payNow["proxy"]), "PayNowName": strOf(payNow["name"]), "PayNowEnabled": payNowEnabled,
		"PixKey": strOf(pix["key"]), "PixName": strOf(pix["name"]), "PixCity": strOf(pix["city"]), "PixEnabled": pixEnabled,
		"Swiss": swiss, "SwissFields": shopSwissFields, "SwissEnabled": swissEnabled,
		"UPIVPA": strOf(upi["vpa"]), "UPIName": strOf(upi["name"]), "UPIEnabled": upiEnabled,
		"SwishPayee": strOf(swish["payee"]), "SwishEnabled": swishEnabled,
		"PayPalUser": strOf(paypal["user"]), "PayPalEnabled": paypalEnabled,
		"References": references, "PaymentLink": strOf(linkMethod["url"]),
		"PaymentLinkLabel": strOf(linkMethod["label"]), "PaymentLinkEnabled": linkEnabled,
		"DecrementStock": settings["decrementStock"] != false,
		"Terms":          termsForForm, "ReverseCharge": settings["reverseCharge"] == true, "PricesIncludeVAT": settings["pricesIncludeVat"] != false, "VATPercent": float64(shopVATRate(settings)) / 100,
		"PublicDefault": st.defaultView("public") == "board-view-shop", "Shop": shopLocation(b, "", ""),
	})
}
