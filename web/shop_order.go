package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/boombuler/barcode"
	"github.com/boombuler/barcode/code128"
	"github.com/boombuler/barcode/qr"
	"golang.org/x/text/unicode/norm"
	"html/template"
	"image"
	"image/draw"
	"image/png"
	"math/bits"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func shopOrderQuote(board string, lines []shopCartLine, total int64, currency string, settings bson.M) string {
	values := make([][]any, 0, len(lines))
	for _, line := range lines {
		values = append(values, []any{line.ID, line.Title, line.SKU, line.Quantity, line.Unit, line.StockTracked})
	}
	instructions := shopManualInstructions(settings, "en", currency)
	_, link := shopMethod(shopPaymentMethods(settings), "link")
	_, paypal := shopMethod(shopPaymentMethods(settings), "paypal")
	encoded, _ := json.Marshal([]any{
		board, values, total, currency,
		settings["ordersBoardId"], settings["ordersListId"], settings["termsUrl"],
		settings["vatPercent"], settings["pricesIncludeVat"], settings["reverseCharge"] == true, settings["decrementStock"] != false,
		strOf(settings["stockFieldId"]),
		settings["paymentTermsDays"], settings["penaltyInterestPercent"],
		settings["billingIssuerCountry"], settings["billingIssuerEmail"], settings["billingIssuerPhone"], settings["billingIssuerWebsite"],
		settings["billingIssuerName"], settings["billingIssuerBusinessID"], settings["billingIssuerVATID"], settings["billingIssuerAddress"], settings["billingFooter"],
		settings["referenceType"], instructions, strOf(link["url"]), strOf(link["label"]), strOf(paypal["user"]),
	})
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

func shopPaymentURL(template, amount, currency, number string, references ...string) string {
	if !strings.HasPrefix(template, "https://") || utf16Len(template) > 2000 ||
		strings.ContainsAny(template, " \t\r\n<>\"'") {
		return ""
	}
	// Order substitutions must never select the payment host.
	destination, err := url.Parse(template)
	if err != nil || destination.Hostname() == "" || destination.User != nil || strings.ContainsAny(destination.Host, "{}") {
		return ""
	}
	reference := ""
	if len(references) > 0 {
		reference = references[0]
	}
	value := strings.NewReplacer("{amount}", url.QueryEscape(amount), "{currency}", url.QueryEscape(currency),
		"{number}", url.QueryEscape(number), "{reference}", url.QueryEscape(reference)).Replace(template)
	link, err := url.Parse(value)
	if err != nil || link.Scheme != "https" || link.Hostname() == "" || link.User != nil ||
		link.Host != destination.Host {
		return ""
	}
	return value
}

func shopLuhn(value string) string {
	sum := 0
	for i := len(value) - 1; i >= 0; i-- {
		digit := int(value[i] - '0')
		if (len(value)-1-i)%2 == 0 {
			digit *= 2
			if digit > 9 {
				digit -= 9
			}
		}
		sum += digit
	}
	return value + strconv.Itoa((10-sum%10)%10)
}

func shopDanishLine(creditor, reference string, number int64) string {
	if len(creditor) != 8 || !shopDigits.MatchString(creditor) {
		return ""
	}
	var base strings.Builder
	for _, c := range reference {
		if c >= '0' && c <= '9' {
			base.WriteRune(c)
		}
	}
	digits := base.String()
	if digits == "" {
		if number < 1 {
			return ""
		}
		digits = strconv.FormatInt(number, 10)
	}
	return fmt.Sprintf("+71<%015s+%s<", shopLuhn(digits[max(0, len(digits)-14):]), creditor)
}

func shopReference(year int, number int64, kind string) string {
	base := fmt.Sprintf("%04d%05d", year, number)
	mod97 := func(value string) int {
		remainder := 0
		for _, digit := range value {
			remainder = (remainder*10 + int(digit-'0')) % 97
		}
		return remainder
	}
	switch kind {
	case "none":
		return ""
	case "be":
		if len(base) > 10 {
			return ""
		}
		ten := strings.Repeat("0", 10-len(base)) + base
		check := mod97(ten)
		if check == 0 {
			check = 97
		}
		return fmt.Sprintf("+++%s/%s/%s%02d+++", ten[:3], ten[3:7], ten[7:], check)
	case "no":
		return shopLuhn(base)
	case "se":
		return shopLuhn(base + strconv.Itoa((len(base)+2)%10))
	}
	if len(base) > 19 {
		return ""
	}
	weights := [3]int{7, 3, 1}
	sum := 0
	for i := len(base) - 1; i >= 0; i-- {
		sum += int(base[i]-'0') * weights[(len(base)-1-i)%3]
	}
	finnish := base + strconv.Itoa((10-sum%10)%10)
	if kind == "fi" {
		return finnish
	}
	return fmt.Sprintf("RF%02d%s", 98-mod97(finnish+"271500"), finnish)
}

var shopPixKey = regexp.MustCompile(`^[!-~]{1,77}$`)
var shopPixIDChars = regexp.MustCompile(`[^a-zA-Z0-9*]`)

func shopEMVASCII(value string, limit int) string {
	var result strings.Builder
	for _, r := range norm.NFD.String(value) {
		if r >= 32 && r <= 126 {
			result.WriteRune(r)
			if result.Len() == limit {
				break
			}
		}
	}
	return result.String()
}

// Static Pix BR Code, matching WeKan's paymentCodes.js.
func shopPixPayload(method bson.M, amount, id string) string {
	key := strings.TrimSpace(strOf(method["key"]))
	name := shopEMVASCII(strOf(method["name"]), 25)
	city := shopEMVASCII(strOf(method["city"]), 15)
	if !shopPixKey.MatchString(key) || strings.TrimSpace(name) == "" || strings.TrimSpace(city) == "" {
		return ""
	}
	tx := shopPixIDChars.ReplaceAllString(shopEMVASCII(id, 25), "")
	if tx == "" {
		tx = "***"
	}
	body := "000201" + shopEMVField("26", "0014br.gov.bcb.pix"+shopEMVField("01", key)) + "520400005303986"
	if amount != "" {
		body += shopEMVField("54", amount)
	}
	body += "5802BR" + shopEMVField("59", name) + shopEMVField("60", city) + shopEMVField("62", shopEMVField("05", tx)) + "6304"
	return shopEMVCRC(body)
}

func shopEMVField(tag, value string) string {
	return fmt.Sprintf("%s%02d%s", tag, len(value), value)
}

func shopEMVCRC(body string) string {
	crc := uint16(0xffff)
	for _, b := range []byte(body) {
		crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return fmt.Sprintf("%s%04X", body, crc)
}

var shopThaiTarget = regexp.MustCompile(`^[+]?[0-9 ()-]+$`)
var shopSingaporePhone = regexp.MustCompile(`^([+]?65[0-9]{8}|[89][0-9]{7})$`)
var shopUEN = regexp.MustCompile(`^[0-9a-zA-Z]{9,10}$`)

func shopPromptPay(target, amount string) string {
	if !shopThaiTarget.MatchString(target) {
		return ""
	}
	digits := strings.NewReplacer("+", "", " ", "", "-", "", "(", "", ")", "").Replace(target)
	tag := "01"
	switch len(digits) {
	case 15:
		tag = "03"
	case 13:
		tag = "02"
	default:
		digits = strings.TrimPrefix(strings.TrimPrefix(digits, "66"), "0")
		if len(digits) != 9 {
			return ""
		}
		digits = "0066" + digits
	}
	account := "0016A000000677010111" + shopEMVField(tag, digits)
	return shopEMVCRC("000201010212" + shopEMVField("29", account) + "5303764" + shopEMVField("54", amount) + "5802TH6304")
}

func shopPayNow(proxy, name, amount, id string) string {
	proxy = strings.ReplaceAll(proxy, " ", "")
	kind := "2"
	if shopSingaporePhone.MatchString(proxy) {
		kind = "0"
		proxy = "+65" + proxy[len(proxy)-8:]
	} else if shopUEN.MatchString(proxy) {
		proxy = strings.ToUpper(proxy)
	} else {
		return ""
	}
	name = shopEMVASCII(name, 25)
	if strings.TrimSpace(name) == "" {
		return ""
	}
	account := "0009SG.PAYNOW0101" + kind + shopEMVField("02", proxy) + "03010"
	body := "000201010212" + shopEMVField("26", account) + "520400005303702" + shopEMVField("54", amount) + "5802SG" + shopEMVField("59", name) + "6009Singapore"
	if id != "" {
		body += shopEMVField("62", shopEMVField("01", shopEMVASCII(id, 25)))
	}
	return shopEMVCRC(body + "6304")
}

var shopBankBIN = regexp.MustCompile(`^[0-9]{6}$`)
var shopVietAccount = regexp.MustCompile(`^[0-9A-Za-z]{1,19}$`)
var shopFPSID = regexp.MustCompile(`^[0-9]{7,9}$`)
var shopFPSPhone = regexp.MustCompile(`^[+]?852-?[0-9]{8}$`)
var shopFPSEmail = regexp.MustCompile(`^[^@[:space:]]+@[^@[:space:]]+[.][^@[:space:]]+$`)

func shopVietQR(bin, account, amount, id string) string {
	account = strings.ReplaceAll(account, " ", "")
	if !shopBankBIN.MatchString(bin) || !shopVietAccount.MatchString(account) {
		return ""
	}
	bank := "0010A000000727" + shopEMVField("01", shopEMVField("00", bin)+shopEMVField("01", account)) + "0208QRIBFTTA"
	body := "000201010212" + shopEMVField("38", bank) + "5303704" + shopEMVField("54", amount) + "5802VN"
	if id != "" {
		body += shopEMVField("62", shopEMVField("08", shopEMVASCII(id, 25)))
	}
	return shopEMVCRC(body + "6304")
}

func shopFPS(proxy, name, amount, id string) string {
	phone := strings.ReplaceAll(proxy, " ", "")
	var sub string
	switch {
	case shopFPSID.MatchString(proxy):
		sub = shopEMVField("02", proxy)
	case shopFPSPhone.MatchString(phone):
		sub = shopEMVField("03", "+852-"+phone[len(phone)-8:])
	case len(proxy) <= 64 && shopFPSEmail.MatchString(proxy) && shopEMVASCII(proxy, 64) == proxy:
		sub = shopEMVField("04", proxy)
	default:
		return ""
	}
	name = shopEMVASCII(name, 25)
	if name == "" {
		name = "NA"
	}
	body := "000201010212" + shopEMVField("26", "0012hk.com.hkicl"+sub) + "520400005303344" + shopEMVField("54", amount) + "5802HK" + shopEMVField("59", name) + "6002HK"
	if id != "" {
		body += shopEMVField("62", shopEMVField("05", shopEMVASCII(id, 25)))
	}
	return shopEMVCRC(body + "6304")
}

var shopDigits = regexp.MustCompile(`^[0-9]+$`)

func shopPlatba(iban, bic, amount, id, reference string) string {
	if !validShopIBAN(iban) || (bic != "" && !shopBIC.MatchString(bic)) {
		return ""
	}
	if bic != "" {
		iban += "+" + bic
	}
	body := "SPD*1.0*ACC:" + iban + "*AM:" + amount + "*CC:CZK"
	if id != "" {
		body += "*MSG:" + strings.ReplaceAll(shopEMVASCII(id, 60), "*", "%2A")
	}
	if shopDigits.MatchString(reference) {
		body += "*X-VS:" + reference[max(0, len(reference)-10):]
	}
	return body
}

func shopZBP(account, name, nip, amount, id string) string {
	account = strings.TrimPrefix(normalizeShopBankCode(account), "PL")
	nip = strings.NewReplacer("-", "", " ", "").Replace(nip)
	if len(account) != 26 || !shopDigits.MatchString(account) || !validShopIBAN("PL"+account) ||
		(nip != "" && (len(nip) != 10 || !shopDigits.MatchString(nip))) || name == "" ||
		!shopSEPAAmount.MatchString(amount) || amount == "0.00" || len(amount) > 7 {
		return ""
	}
	clean := strings.NewReplacer("|", " ", "\\", " ")
	recipient := []rune(clean.Replace(name))
	title := []rune(clean.Replace(id))
	return fmt.Sprintf("%s|PL|%s|%06s|%s|%s|||", nip, account, strings.ReplaceAll(amount, ".", ""),
		string(recipient[:min(len(recipient), 20)]), string(title[:min(len(title), 32)]))
}

var shopHUAccount = regexp.MustCompile(`^HU[0-9]{26}$`)
var shopRSAccount = regexp.MustCompile(`^[0-9]{18}$`)
var shopRSShort = regexp.MustCompile(`^([0-9]{3})-([0-9]{1,13})-([0-9]{2})$`)

func shopMNB(iban, bic, name, amount, due, id string) string {
	name, valid := shopContactField(name, 70, false)
	if !valid || name == "" || !shopHUAccount.MatchString(iban) || !validShopIBAN(iban) || !shopBIC.MatchString(bic) || len(due) != 8 {
		return ""
	}
	cents, err := strconv.ParseInt(strings.ReplaceAll(amount, ".", ""), 10, 64)
	if err != nil || cents < 50 {
		return ""
	}
	whole := cents / 100
	if cents%100 >= 50 {
		whole++
	}
	return strings.Join([]string{"HCT", "001", "1", bic, name, iban, "HUF" + strconv.FormatInt(whole, 10), due + "235959+1", "", id, "", "", "", "", "", "", ""}, "\n")
}

func shopIPSAccount(raw string) string {
	account := strings.ReplaceAll(raw, " ", "")
	if parts := shopRSShort.FindStringSubmatch(account); parts != nil {
		account = parts[1] + fmt.Sprintf("%013s", parts[2]) + parts[3]
	}
	if !shopRSAccount.MatchString(account) {
		return ""
	}
	return account
}

func shopIPS(account, name, amount, id, reference string) string {
	account = shopIPSAccount(account)
	name, valid := shopContactField(name, 70, false)
	if account == "" || !valid || name == "" {
		return ""
	}
	clean := strings.NewReplacer("|", " ", "\\", " ")
	body := "K:PR|V:01|C:1|R:" + account + "|N:" + clean.Replace(name) + "|I:RSD" + strings.ReplaceAll(amount, ".", ",") + "|SF:289"
	if id != "" {
		body += "|S:" + clean.Replace(id[:min(len(id), 35)])
	}
	if reference != "" {
		body += "|RO:" + reference[:min(len(reference), 25)]
	}
	return body
}

func shopRegionalPayment(settings bson.M, currency, amount, id, reference string, created time.Time) (shopInstructions, string) {
	var info shopInstructions
	var payload string
	switch currency {
	case "HUF":
		_, method := shopMethod(shopPaymentMethods(settings), "mnb")
		info = shopInstructions{msg("billing-method-mnb"), strOf(method["name"]), normalizeShopBankCode(strOf(method["iban"]))}
		if terms, ok := shopTerms(settings["paymentTermsDays"], nil); ok {
			due := created.UTC().Add(time.Hour).AddDate(0, 0, terms.Days).Format("20060102")
			payload = shopMNB(info.Details, normalizeShopBankCode(strOf(method["bic"])), info.Name, amount, due, id)
		}
	case "RSD":
		_, method := shopMethod(shopPaymentMethods(settings), "ips")
		info = shopInstructions{msg("billing-method-ips"), strOf(method["name"]), shopIPSAccount(strOf(method["account"]))}
		payload = shopIPS(info.Details, info.Name, amount, id, reference)
	case "CZK":
		_, method := shopMethod(shopPaymentMethods(settings), "spayd")
		info = shopInstructions{msg("billing-method-spayd"), normalizeShopBankCode(strOf(method["iban"])), normalizeShopBankCode(strOf(method["bic"]))}
		payload = shopPlatba(info.Name, info.Details, amount, id, reference)
	case "PLN":
		_, method := shopMethod(shopPaymentMethods(settings), "zbp")
		info = shopInstructions{msg("billing-method-zbp"), strOf(method["name"]), strOf(method["account"])}
		payload = shopZBP(info.Details, info.Name, strOf(method["nip"]), amount, id)
	case "VND":
		_, method := shopMethod(shopPaymentMethods(settings), "vietqr")
		info = shopInstructions{msg("billing-method-vietqr"), strOf(method["bin"]), strOf(method["account"])}
		payload = shopVietQR(info.Name, info.Details, amount, id)
	case "HKD":
		_, method := shopMethod(shopPaymentMethods(settings), "fps")
		info = shopInstructions{msg("billing-method-fps"), strOf(method["name"]), strOf(method["proxy"])}
		payload = shopFPS(info.Details, info.Name, amount, id)
	case "THB":
		_, method := shopMethod(shopPaymentMethods(settings), "promptpay")
		info = shopInstructions{msg("billing-method-promptpay"), "", strOf(method["target"])}
		payload = shopPromptPay(info.Details, amount)
	case "SGD":
		_, method := shopMethod(shopPaymentMethods(settings), "paynow")
		info = shopInstructions{msg("billing-method-paynow"), strOf(method["name"]), strOf(method["proxy"])}
		payload = shopPayNow(info.Details, info.Name, amount, id)
	}
	return info, payload
}

var shopWalletKinds = []struct {
	Kind, Label, Currency string
	Address               *regexp.Regexp
}{
	{"bitcoin", msg("billing-method-bitcoin"), "BTC", regexp.MustCompile("^(bc1[ac-hj-np-z02-9]{11,87}|[13][a-km-zA-HJ-NP-Z1-9]{25,34})$")},
	{"ethereum", msg("billing-method-ethereum"), "ETH", regexp.MustCompile("^0x[0-9a-fA-F]{40}$")},
	{"litecoin", msg("billing-method-litecoin"), "LTC", regexp.MustCompile("^(ltc1[ac-hj-np-z02-9]{11,87}|[LM3][a-km-zA-HJ-NP-Z1-9]{26,33})$")},
}

type shopWallet struct{ Kind, Address string }

func (wallet shopWallet) link(currency, amount, issuer, id string) string {
	for _, spec := range shopWalletKinds {
		if wallet.Kind != spec.Kind || !spec.Address.MatchString(wallet.Address) {
			continue
		}
		uri := spec.Kind + ":" + wallet.Address
		var query []string
		if currency == spec.Currency {
			if spec.Kind == "ethereum" {
				// Eight decimal places in Shop, eighteen in wei. Avoid integer overflow.
				wei := strings.TrimLeft(strings.Replace(amount, ".", "", 1)+"0000000000", "0")
				if wei == "" {
					wei = "0"
				}
				return uri + "?value=" + url.QueryEscape(wei)
			}
			query = append(query, "amount="+url.QueryEscape(amount))
		}
		if spec.Kind == "bitcoin" && issuer != "" {
			query = append(query, "label="+shopURIComponent(issuer))
		}
		if spec.Kind != "ethereum" && id != "" {
			query = append(query, "message="+shopURIComponent(id))
		}
		if len(query) > 0 {
			uri += "?" + strings.Join(query, "&")
		}
		return uri
	}
	return ""
}

func shopWallets(settings bson.M) []shopWallet {
	var wallets []shopWallet
	for _, spec := range shopWalletKinds {
		_, method := shopMethod(shopPaymentMethods(settings), spec.Kind)
		address := strOf(method["address"])
		if spec.Address.MatchString(address) {
			wallets = append(wallets, shopWallet{spec.Kind, address})
		}
	}
	return wallets
}

var shopUPIAddress = regexp.MustCompile(`^[A-Za-z0-9._-]{2,256}@[A-Za-z][A-Za-z0-9.-]{1,63}$`)

func shopUPIRecipient(settings bson.M, currency string) (string, string) {
	if currency != "INR" {
		return "", ""
	}
	_, method := shopMethod(shopPaymentMethods(settings), "upi")
	vpa := strOf(method["vpa"])
	name, valid := shopContactField(strOf(method["name"]), 99, false)
	if !valid || name == "" || !shopUPIAddress.MatchString(vpa) {
		return "", ""
	}
	return vpa, name
}

func shopURIComponent(value string) string {
	// Match encodeURIComponent in WeKan's paymentCodes.js.
	return strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").Replace(url.QueryEscape(value))
}

func shopUPILink(settings bson.M, currency, amount, id string) string {
	vpa, name := shopUPIRecipient(settings, currency)
	if vpa == "" || amount == "0.00" {
		return ""
	}
	return "upi://pay?pa=" + url.QueryEscape(vpa) + "&pn=" + shopURIComponent(name) +
		"&am=" + url.QueryEscape(amount) + "&cu=INR&tn=" + url.QueryEscape(id) + "&tr=" + url.QueryEscape(id)
}

var shopSwishDigits = regexp.MustCompile(`^[0-9]{6,15}$`)

func shopSwishNumber(raw string) string {
	number := strings.ReplaceAll(strings.Join(strings.Fields(raw), ""), "-", "")
	if !shopSwishDigits.MatchString(number) {
		return ""
	}
	return number
}

func shopSwishPayee(settings bson.M, currency string) string {
	if currency != "SEK" {
		return ""
	}
	_, method := shopMethod(shopPaymentMethods(settings), "swish")
	return shopSwishNumber(strOf(method["payee"]))
}

var shopPayPalName = regexp.MustCompile(`^[A-Za-z0-9]{1,20}$`)

func shopPayPalURL(name, amount, currency string) string {
	if !shopPayPalName.MatchString(name) || !shopDecimal.MatchString(amount) || !shopCurrency.MatchString(currency) {
		return ""
	}
	return "https://paypal.me/" + name + "/" + amount + currency
}

func shopPaymentMethods(settings bson.M) bson.A {
	methods, _ := settings["paymentMethods"].(bson.A)
	return methods
}

func shopMethod(methods bson.A, kind string) (int, bson.M) {
	for i, raw := range methods {
		entry := asM(raw)
		method := asM(entry["method"])
		if method["type"] == kind && entry["enabled"] != false {
			return i, method
		}
	}
	return -1, nil
}

// The editor can update an existing disabled method without adding an enabled copy.
func shopEditableMethod(methods bson.A, kind string) (int, bson.M) {
	if index, method := shopMethod(methods, kind); index >= 0 {
		return index, method
	}
	for i, raw := range methods {
		method := asM(asM(raw)["method"])
		if method["type"] == kind {
			return i, method
		}
	}
	return -1, nil
}

var shopManualMethods = []struct{ Kind, Label, Field string }{
	{"bank-transfer", msg("billing-method-bank-transfer"), "bankDetails"},
	{"cash", msg("billing-method-cash"), "cashDetails"},
	{"cheque", msg("billing-method-cheque"), "chequeDetails"},
	{"invoice", msg("billing-invoice"), "invoiceDetails"},
	{"other", msg("billing-method-other"), "otherDetails"},
}

var shopIBAN = regexp.MustCompile(`^[A-Z]{2}[0-9]{2}[A-Z0-9]{10,30}$`)
var shopBIC = regexp.MustCompile(`^[A-Z]{6}[A-Z0-9]{2}([A-Z0-9]{3})?$`)

func normalizeShopBankCode(code string) string {
	return strings.ToUpper(strings.Join(strings.Fields(code), ""))
}

func validShopIBAN(iban string) bool {
	if !shopIBAN.MatchString(iban) {
		return false
	}
	remainder := 0
	for _, c := range iban[4:] + iban[:4] {
		if c >= 'A' {
			remainder = (remainder*100 + int(c-'A') + 10) % 97
		} else {
			remainder = (remainder*10 + int(c-'0')) % 97
		}
	}
	return remainder == 1
}

var shopSEPAAmount = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})[.][0-9]{2}$`)

func shopSEPAPayload(method bson.M, amount, currency, number, reference string) string {
	name, validName := shopContactField(strOf(method["name"]), 70, false)
	iban, bic := normalizeShopBankCode(strOf(method["iban"])), normalizeShopBankCode(strOf(method["bic"]))
	if currency != "EUR" || !shopSEPAAmount.MatchString(amount) || amount == "0.00" ||
		!validName || name == "" ||
		!validShopIBAN(iban) || (bic != "" && !shopBIC.MatchString(bic)) {
		return ""
	}
	fields := []string{"BCD", "002", "1", "SCT", bic, name, iban, "EUR" + amount, ""}
	switch {
	case strings.HasPrefix(reference, "RF"):
		fields = append(fields, reference)
	case reference != "":
		fields = append(fields, "", reference)
	default:
		fields = append(fields, "", number)
	}
	payload := strings.Join(fields, "\n")
	if len(payload) > 331 {
		return ""
	}
	return payload
}

var shopSwissFields = []struct {
	Key, Input, Label string
	Limit             int
}{
	{"name", "swissName", msg("billing-field-name"), 70},
	{"street", "swissStreet", msg("billing-field-street"), 70},
	{"building", "swissBuilding", msg("billing-field-building"), 16},
	{"postcode", "swissPostcode", msg("billing-field-postcode"), 16},
	{"town", "swissTown", msg("billing-field-town"), 35},
	{"country", "swissCountry", msg("billing-country"), 2},
}
var swissIBAN = regexp.MustCompile(`^(CH|LI)[0-9]{7}[A-Z0-9]{12}$`)
var swissCountry = regexp.MustCompile(`^[A-Z]{2}$`)

// SIX QR-bill guidelines, Annex B: recursive modulo 10.
func shopQRRDigit(body string) int {
	table := [...]int{0, 9, 4, 6, 8, 2, 7, 1, 3, 5}
	carry := 0
	for _, digit := range body {
		carry = table[(carry+int(digit-'0'))%10]
	}
	return (10 - carry) % 10
}

func shopSwissReference(id string) string {
	// Two 40-bit chunks of the order digest, each padded to 13 digits.
	if len(id) != 32 {
		return ""
	}
	a, errA := strconv.ParseUint(id[:10], 16, 40)
	b, errB := strconv.ParseUint(id[10:20], 16, 40)
	if errA != nil || errB != nil {
		return ""
	}
	body := fmt.Sprintf("%013d%013d", a, b)
	return body + strconv.Itoa(shopQRRDigit(body))
}

func shopSwissCreditor(method bson.M, currency string) []string {
	iban := normalizeShopBankCode(strOf(method["iban"]))
	if !swissIBAN.MatchString(iban) || !validShopIBAN(iban) || (currency != "CHF" && currency != "EUR") {
		return nil
	}
	lines := []string{"SPC", "0200", "1", iban, "S"}
	for _, field := range shopSwissFields {
		value, ok := shopContactField(strOf(method[field.Key]), field.Limit, false)
		if !ok || (value == "" && field.Key != "street" && field.Key != "building") ||
			(field.Key == "country" && !swissCountry.MatchString(value)) {
			return nil
		}
		lines = append(lines, value)
	}
	return lines
}

func shopSwissPayload(method bson.M, currency, amount, reference, id string) (string, string) {
	lines := shopSwissCreditor(method, currency)
	if lines == nil || !shopSEPAAmount.MatchString(amount) || amount == "0.00" {
		return "", ""
	}
	iban := lines[3]
	qrr := ""
	lines = append(lines, make([]string, 7)...)
	lines = append(lines, amount, currency)
	lines = append(lines, make([]string, 7)...)
	if iban[4:9] >= "30000" && iban[4:9] <= "31999" {
		qrr = shopSwissReference(id)
		if qrr == "" {
			return "", ""
		}
		lines = append(lines, "QRR", qrr)
	} else if strings.HasPrefix(reference, "RF") {
		lines = append(lines, "SCOR", reference)
	} else {
		lines = append(lines, "NON", "")
	}
	return strings.Join(append(lines, id, "EPD", ""), "\r\n"), qrr
}

var fiAccount = regexp.MustCompile(`^FI[0-9]{16}$`)

func shopFinnishIBAN(iban string) bool {
	return fiAccount.MatchString(iban) && validShopIBAN(iban)
}

// The reference comes from shopReference. Shop orders have no invoice due date.
func shopFinnishCode(iban, amount, reference, kind string) string {
	if !shopFinnishIBAN(iban) || amount == "0.00" || !shopSEPAAmount.MatchString(amount) || reference == "" {
		return ""
	}
	cents := strings.ReplaceAll(amount, ".", "")
	if len(cents) > 8 {
		cents = "00000000"
	}
	common := iban[2:] + fmt.Sprintf("%08s", cents)
	if strings.HasPrefix(reference, "RF") && len(reference) > 4 && len(reference) <= 25 {
		return "5" + common + reference[2:4] + fmt.Sprintf("%021s", reference[4:]) + "000000"
	}
	if kind == "fi" && len(reference) <= 20 {
		return "4" + common + "000" + fmt.Sprintf("%020s", reference) + "000000"
	}
	return ""
}

func shopFinnishImage(digits string) template.URL {
	if len(digits) != 54 {
		return ""
	}
	code, err := code128.Encode(digits)
	if err != nil {
		return ""
	}
	return shopBarcodePNG(code, code.Bounds().Dx()*3, 144, 30, false)
}

func shopPaymentImage(payload string) template.URL {
	if payload == "" {
		return ""
	}
	code, err := qr.Encode(payload, qr.M, qr.Unicode)
	if err != nil {
		return ""
	}
	// Render at a fixed scale so the quiet zone is always four white modules.
	const scale, margin = 4, 4
	symbolSize := code.Bounds().Dx() * scale
	return shopBarcodePNG(code, symbolSize, symbolSize, margin*scale, strings.HasPrefix(payload, "SPC\r\n0200\r\n"))
}

func shopBarcodePNG(code barcode.Barcode, width, height, padding int, swiss bool) template.URL {
	symbol, err := barcode.Scale(code, width, height)
	if err != nil {
		return ""
	}
	canvas := image.NewGray(image.Rect(0, 0, width+2*padding, height+2*padding))
	draw.Draw(canvas, canvas.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(canvas, symbol.Bounds().Add(image.Pt(padding, padding)), symbol, image.Point{}, draw.Src)
	if swiss {
		// Match the 7/46 central cross in client/lib/paymentCodeSvg.js.
		center, side := padding+width/2, width*7/46
		rect := func(w, h int, color image.Image) {
			draw.Draw(canvas, image.Rect(center-w, center-h, center+w, center+h), color, image.Point{}, draw.Src)
		}
		rect(side/2, side/2, image.White)
		rect(side*44/100, side*44/100, image.Black)
		rect(side/10, side*3/10, image.White)
		rect(side*3/10, side/10, image.White)
	}
	var out bytes.Buffer
	if png.Encode(&out, canvas) != nil {
		return ""
	}
	// The scheme and media type are constants, and the rest is encoded PNG.
	return template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(out.Bytes()))
}

type shopInstructions struct{ Label, Name, Details string }

func shopManualInstructions(settings bson.M, lang, currency string) []shopInstructions {
	return shopOrderInstructions(settings, lang, currency, "", 0)
}

func shopOrderInstructions(settings bson.M, lang, currency, reference string, number int64) []shopInstructions {
	var instructions []shopInstructions
	for _, option := range shopManualMethods {
		_, method := shopMethod(shopPaymentMethods(settings), option.Kind)
		if details := strOf(method["details"]); details != "" {
			name := strOf(method["name"])
			if option.Kind == "other" {
				name = strOf(method["label"])
			}
			instructions = append(instructions, shopInstructions{tr(lang, option.Label), name, details})
		}
	}
	_, sepa := shopMethod(shopPaymentMethods(settings), "sepa")
	if iban := normalizeShopBankCode(strOf(sepa["iban"])); currency == "EUR" && validShopIBAN(iban) {
		details := iban
		if bic := normalizeShopBankCode(strOf(sepa["bic"])); bic != "" {
			details += "\n" + bic
		}
		instructions = append(instructions, shopInstructions{"SEPA", strOf(sepa["name"]), details})
	}
	if payee := shopSwishPayee(settings, currency); payee != "" {
		instructions = append(instructions, shopInstructions{tr(lang, msg("billing-method-swish")), "", payee})
	}
	if vpa, name := shopUPIRecipient(settings, currency); vpa != "" {
		instructions = append(instructions, shopInstructions{tr(lang, msg("billing-method-upi")), name, vpa})
	}
	if currency == "BRL" {
		_, pix := shopMethod(shopPaymentMethods(settings), "pix")
		if shopPixPayload(pix, "", "") != "" {
			instructions = append(instructions, shopInstructions{tr(lang, msg("billing-method-pix")), strOf(pix["name"]), strOf(pix["key"])})
		}
	}
	_, fi := shopMethod(shopPaymentMethods(settings), "fi-bank")
	if iban := normalizeShopBankCode(strOf(fi["iban"])); currency == "EUR" && shopFinnishIBAN(iban) {
		if bic := normalizeShopBankCode(strOf(fi["bic"])); bic != "" {
			iban += "\n" + bic
		}
		instructions = append(instructions, shopInstructions{tr(lang, msg("billing-method-fi-bank")), strOf(fi["name"]), iban})
	}
	_, swiss := shopMethod(shopPaymentMethods(settings), "swiss-qr")
	if shopSwissCreditor(swiss, currency) != nil {
		instructions = append(instructions, shopInstructions{tr(lang, msg("billing-method-swiss-qr")), strOf(swiss["name"]), normalizeShopBankCode(strOf(swiss["iban"]))})
	}
	if info, payload := shopRegionalPayment(settings, currency, "1.00", "", "", time.Time{}); payload != "" {
		info.Label = tr(lang, info.Label)
		instructions = append(instructions, info)
	}
	if currency == "DKK" {
		_, method := shopMethod(shopPaymentMethods(settings), "dk-fik")
		creditor := strOf(method["creditor"])
		if len(creditor) == 8 && shopDigits.MatchString(creditor) {
			details := tr(lang, msg("billing-field-creditor")) + " " + creditor
			if number > 0 {
				details = shopDanishLine(creditor, reference, number)
			}
			instructions = append(instructions, shopInstructions{tr(lang, msg("billing-method-dk-fik")), "", details})
		}
	}
	for _, wallet := range shopWallets(settings) {
		instructions = append(instructions, shopInstructions{tr(lang, "billing-method-"+wallet.Kind), "", wallet.Address})
	}
	return instructions
}

type shopOrderLine struct {
	CardID       string `bson:"cardId"`
	Title        string `bson:"title"`
	SKU          string `bson:"sku"`
	Quantity     int    `bson:"quantity"`
	UnitMinor    int64  `bson:"unitMinor"`
	LineMinor    int64  `bson:"lineMinor"`
	StockFieldID string `bson:"stockFieldId,omitempty"`
}

var issuerCountryCode = regexp.MustCompile(`^[A-Za-z]{2}$`)

var issuerContactFields = []struct {
	Key, Label string
	Limit      int
}{
	{"billingIssuerCountry", msg("billing-country"), 2},
	{"billingIssuerEmail", msg("email"), 200},
	{"billingIssuerPhone", msg("billing-phone"), 50},
	{"billingIssuerWebsite", msg("billing-website"), 200},
}

func issuerContactValue(field, raw string, limit int) (string, bool) {
	value, ok := shopContactField(raw, limit, false)
	if field == "billingIssuerCountry" && value != "" {
		if !issuerCountryCode.MatchString(value) {
			return "", false
		}
		value = strings.ToUpper(value)
	}
	return value, ok
}

type shopPaymentTerms struct {
	Days int     `bson:"paymentTermsDays"`
	Rate float64 `bson:"penaltyInterestPercent"`
}

type shopOrderBilling struct {
	ReverseCharge bool               `bson:"reverseCharge,omitempty"`
	Terms         *shopPaymentTerms  `bson:",inline"`
	Country       string             `bson:"issuerCountry,omitempty"`
	Email         string             `bson:"email,omitempty"`
	Phone         string             `bson:"phone,omitempty"`
	Website       string             `bson:"website,omitempty"`
	IssuerName    string             `bson:"issuerName,omitempty"`
	BusinessID    string             `bson:"businessId,omitempty"`
	VATID         string             `bson:"vatId,omitempty"`
	Address       string             `bson:"address,omitempty"`
	Footer        string             `bson:"footer,omitempty"`
	Reference     string             `bson:"reference,omitempty"`
	PaymentLink   string             `bson:"paymentLink,omitempty"`
	PayPalLink    string             `bson:"paypalLink,omitempty"`
	SEPAPayload   string             `bson:"sepaPayload,omitempty"`
	Instructions  []shopInstructions `bson:"instructions,omitempty"`
}

// Match invoiceLinesOf in models/lib/shop.js. Allocate the rounding
// remainder to the last product and omit fractional minor-unit prices.
func shopInvoiceLines(lines []shopOrderLine, net int64) []bson.M {
	var gross int64
	for _, line := range lines {
		gross += line.LineMinor
	}
	left := net
	result := make([]bson.M, 0, len(lines))
	for i, line := range lines {
		amount := left
		if i < len(lines)-1 && gross > 0 {
			hi, lo := bits.Mul64(uint64(line.LineMinor), uint64(net))
			q, r := bits.Div64(hi, lo, uint64(gross))
			amount = int64(q)
			if r*2 >= uint64(gross) {
				amount++
			}
			if amount > left {
				amount = left
			}
		}
		left -= amount
		title := fmt.Sprintf("%d × %s", line.Quantity, strings.TrimSpace(line.Title))
		if line.SKU != "" {
			title += " (" + strings.TrimSpace(line.SKU) + ")"
		}
		if chars := []rune(title); len(chars) > 500 {
			title = string(chars[:500])
		}
		item := bson.M{"kind": "product", "cardId": line.CardID, "title": title, "quantity": line.Quantity, "amountMinor": amount}
		if line.Quantity > 0 && amount%int64(line.Quantity) == 0 {
			item["unitMinor"] = amount / int64(line.Quantity)
		}
		result = append(result, item)
	}
	return result
}

type shopOrderRecord struct {
	InvoiceID     string           `bson:"invoiceId,omitempty"`
	InvoiceNumber string           `bson:"invoiceNumber,omitempty"`
	InvoiceLines  []bson.M         `bson:"invoiceLines"`
	VATPercent    float64          `bson:"vatPercent"`
	Billing       shopOrderBilling `bson:"billing,omitempty"`
	Currency      string           `bson:"currency"`
	NetMinor      int64            `bson:"netMinor"`
	VATMinor      int64            `bson:"vatMinor"`
	TotalMinor    int64            `bson:"totalMinor"`
	Lines         []shopOrderLine  `bson:"lines"`
}

type shopReceipt struct {
	InvoiceNumber                                                              string
	Wallets                                                                    []shopWallet
	ReverseCharge                                                              bool
	Terms                                                                      *shopPaymentTerms
	IssuerContact                                                              map[string]string
	FinnishCode                                                                string
	SwissReference                                                             string
	RegionalLabel                                                              string
	RegionalImage, SwissImage, FinnishImage, PixImage, SwishImage, SEPAImage   template.URL
	Total, Reference, Payment, PayPal, UPI                                     string
	PaymentLabel, Issuer, IssuerBusinessID, IssuerVATID, IssuerAddress, Footer string
	Net, VAT                                                                   string
	Instructions                                                               []shopInstructions
}

func (receipt shopReceipt) writeTerms(out *strings.Builder, lang string) {
	if receipt.Terms != nil {
		fmt.Fprintln(out, tr(lang, msg("billing-payment-terms"))+":", receipt.Terms.Days)
		fmt.Fprintf(out, "%s: %v%%\n", tr(lang, msg("billing-penalty-interest")), receipt.Terms.Rate)
	}
}

func (receipt shopReceipt) writeTotals(out *strings.Builder, lang string) {
	if receipt.ReverseCharge {
		fmt.Fprintln(out, tr(lang, msg("billing-reverse-charge")))
	}
	if receipt.Net != "" {
		fmt.Fprintln(out, tr(lang, msg("billing-net"))+":", receipt.Net)
		fmt.Fprintln(out, tr(lang, msg("billing-vat"))+":", receipt.VAT)
	}
	fmt.Fprintln(out, tr(lang, msg("billing-total"))+":", receipt.Total)
}

func shopOrderID(board, nonce string) string {
	digest := sha256.Sum256([]byte(board + ":" + nonce))
	return hex.EncodeToString(digest[:16])
}

func shopSubmissionDigest(r *http.Request, u *User) string {
	userID := ""
	if u != nil {
		userID = u.ID
	}
	fields := []string{userID}
	for _, key := range []string{"quote", "name", "email", "phone", "address", "note", "acceptTerms"} {
		fields = append(fields, r.PostForm.Get(key))
	}
	raw, _ := json.Marshal(fields)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func (s *Server) showShopReceipt(w http.ResponseWriter, r *http.Request, shop *Board, u *User, id string, receipt shopReceipt) {
	lang := languageOf(r, u).Tag
	message := strings.ReplaceAll(tr(lang, msg("shop-order-placed")), "__number__", id)
	if receipt.InvoiceNumber != "" || receipt.Terms != nil || len(receipt.IssuerContact) > 0 || receipt.Footer != "" || receipt.IssuerAddress != "" || receipt.IssuerBusinessID != "" || receipt.IssuerVATID != "" || receipt.Issuer != "" || receipt.Net != "" || receipt.Payment != "" || receipt.PayPal != "" || receipt.Reference != "" || len(receipt.Instructions) > 0 {
		amount, currency, _ := strings.Cut(receipt.Total, " ")
		var wallets []map[string]any
		for _, wallet := range receipt.Wallets {
			if link := wallet.link(currency, amount, receipt.Issuer, id); link != "" {
				wallets = append(wallets, map[string]any{"URL": template.URL(link), "Label": tr(lang, "billing-method-"+wallet.Kind), "Image": shopPaymentImage(link)})
			}
		}
		var upi template.URL
		if strings.HasPrefix(receipt.UPI, "upi://pay?pa=") {
			upi = template.URL(receipt.UPI)
		}
		s.render(w, r, "shop_order", http.StatusCreated, map[string]any{
			"PaymentImage": shopPaymentImage(receipt.Payment), "PayPalImage": shopPaymentImage(receipt.PayPal),
			"Title": shop.Title, "User": u, "Total": receipt.Total, "Payment": receipt.Payment, "PaymentLabel": receipt.PaymentLabel, "ReverseCharge": receipt.ReverseCharge, "TaxNet": receipt.Net, "TaxVAT": receipt.VAT,
			"InvoiceNumber": receipt.InvoiceNumber, "Terms": receipt.Terms, "IssuerContact": receipt.IssuerContact, "Issuer": receipt.Issuer, "IssuerBusinessID": receipt.IssuerBusinessID, "IssuerVATID": receipt.IssuerVATID, "IssuerAddress": receipt.IssuerAddress, "Footer": receipt.Footer, "Reference": receipt.Reference, "Instructions": receipt.Instructions, "PayPal": receipt.PayPal,
			"Wallets": wallets, "UPI": upi, "UPIImage": shopPaymentImage(string(upi)), "SwissReference": receipt.SwissReference, "SwissImage": receipt.SwissImage, "FinnishCode": receipt.FinnishCode, "FinnishImage": receipt.FinnishImage, "RegionalLabel": receipt.RegionalLabel, "RegionalImage": receipt.RegionalImage, "PixImage": receipt.PixImage, "SwishImage": receipt.SwishImage, "SEPAImage": receipt.SEPAImage, "Message": message, "Shop": shopLocation(shop, "", ""),
		})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	fmt.Fprintln(w, message)
}

func (s *Server) replayShopReceipt(w http.ResponseWriter, r *http.Request, shop *Board, u *User) bool {
	nonce := r.PostForm.Get("id")
	if !validID(nonce) {
		return false
	}
	id := shopOrderID(shop.ID, nonce)
	var saved struct {
		Receipt shopReceipt `bson:"shopReceipt"`
	}
	err := s.db.Collection("cards").FindOne(r.Context(), bson.M{
		"_id": eq(id), "shopSubmissionDigest": eq(shopSubmissionDigest(r, u)), "deletedAt": nil,
	}).Decode(&saved)
	if err != nil || saved.Receipt.Total == "" {
		return false
	}
	s.showShopReceipt(w, r, shop, u, id, saved.Receipt)
	return true
}

func (s *Server) submitShopOrder(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !sameOrigin(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if r.ParseForm() != nil {
		http.Error(w, "Invalid order", http.StatusBadRequest)
		return
	}
	u := s.currentUser(r)
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if s.replayShopReceipt(w, r, b, u) {
		return
	}
	lanes, _, err := s.boardData(r.Context(), b)
	if err != nil {
		http.Error(w, "Order unavailable", http.StatusServiceUnavailable)
		return
	}
	s.boardShop(w, r, b, u, lanes)
}

func shopContactField(value string, limit int, multiline bool) (string, bool) {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\r\n", "\n"))
	if utf16Len(value) > limit {
		return "", false
	}
	for _, character := range value {
		if unicode.IsControl(character) && !(multiline && character == '\n') {
			return "", false
		}
	}
	return value, true
}

func writeShopOrderText(builder *strings.Builder, value string) {
	for _, line := range strings.Split(value, "\n") {
		fmt.Fprintln(builder, "    "+line)
	}
}

func (s *Server) saveShopOrder(w http.ResponseWriter, r *http.Request, shop *Board, u *User, settings bson.M, lines []shopCartLine, receipt shopReceipt, record shopOrderRecord, quote string) {
	total := receipt.Total
	lang := languageOf(r, u).Tag
	if r.PostForm.Get("quote") != quote {
		http.Error(w, tr(lang, msg("shop-price-changed")), http.StatusConflict)
		return
	}
	name, validName := shopContactField(r.PostForm.Get("name"), 100, false)
	email, validEmail := shopContactField(r.PostForm.Get("email"), 254, false)
	phone, validPhone := shopContactField(r.PostForm.Get("phone"), 40, false)
	delivery, validDelivery := shopContactField(r.PostForm.Get("address"), 500, true)
	note, validNote := shopContactField(r.PostForm.Get("note"), 1000, true)
	address, err := mail.ParseAddress(email)
	nonce := r.PostForm.Get("id")
	if !validID(nonce) || !validName || !validEmail || !validPhone || !validDelivery || !validNote ||
		name == "" || err != nil || address.Address != email ||
		(shopTermsURL(strOf(settings["termsUrl"])) != "" && r.PostForm.Get("acceptTerms") != "1") {
		http.Error(w, "Invalid order details", http.StatusBadRequest)
		return
	}
	boardID, listID := strOf(settings["ordersBoardId"]), strOf(settings["ordersListId"])
	if boardID == "" {
		boardID = shop.ID
	}
	ctx := r.Context()
	swimlane, err := s.shopOrderSwimlane(ctx, boardID, listID)
	if err != nil {
		http.Error(w, "Order destination unavailable", http.StatusConflict)
		return
	}
	pinned, err := s.db.Collection("boards").UpdateOne(ctx, bson.M{
		"_id": eq(boardID), "permission": "private", "archived": bson.M{"$ne": true}, "deletedAt": nil,
	}, bson.M{"$set": bson.M{"shopOrderPrivacy": true}})
	if err != nil || pinned.MatchedCount == 0 {
		http.Error(w, "Order destination unavailable", http.StatusConflict)
		return
	}

	id := shopOrderID(shop.ID, nonce)
	userID := ""
	if u != nil {
		userID = u.ID
	}
	var description strings.Builder
	for _, entry := range []struct{ label, value string }{
		{msg("billing-issuer"), receipt.Issuer}, {msg("billing-business-id"), receipt.IssuerBusinessID}, {msg("billing-vat-id"), receipt.IssuerVATID},
		{msg("billing-address"), receipt.IssuerAddress},
		{msg("billing-country"), receipt.IssuerContact["billingIssuerCountry"]},
		{msg("email"), receipt.IssuerContact["billingIssuerEmail"]},
		{msg("billing-phone"), receipt.IssuerContact["billingIssuerPhone"]},
		{msg("billing-website"), receipt.IssuerContact["billingIssuerWebsite"]},
		{msg("name"), name}, {msg("email"), email}, {msg("billing-phone"), phone},
		{msg("billing-address"), delivery}, {msg("shop-note"), note},
	} {
		if entry.value != "" {
			fmt.Fprintf(&description, "%s\n\n", tr(lang, entry.label))
			writeShopOrderText(&description, entry.value)
			description.WriteByte('\n')
		}
	}
	receipt.writeTerms(&description, lang)
	for _, line := range lines {
		fmt.Fprintf(&description, "- %s × %d — %s\n", line.Title, line.Quantity, line.Total)
	}
	description.WriteByte('\n')
	receipt.writeTotals(&description, lang)
	if receipt.Footer != "" {
		description.WriteByte('\n')
		writeShopOrderText(&description, receipt.Footer)
		description.WriteByte('\n')
	}
	number, err := s.nextCardNumber(ctx, boardID)
	if err != nil {
		http.Error(w, "Could not save order", http.StatusServiceUnavailable)
		return
	}
	orderTime := time.Now().UTC()
	reference := shopReference(orderTime.Year(), number, strOf(settings["referenceType"]))
	instructions := shopOrderInstructions(settings, lang, record.Currency, reference, number)
	for _, instruction := range instructions {
		description.WriteByte('\n')
		writeShopOrderText(&description, instruction.Label)
		description.WriteByte('\n')
		if instruction.Name != "" {
			writeShopOrderText(&description, instruction.Name)
			description.WriteByte('\n')
		}
		writeShopOrderText(&description, instruction.Details)
		description.WriteByte('\n')
	}
	card := Card{ID: id, BoardID: boardID, ListID: listID, SwimlaneID: swimlane, UserID: userID,
		Title: "Order " + id, Description: description.String(), Type: "cardType-card",
		Members: []string{}, Assignees: []string{}, LabelIDs: []string{}, CardNumber: number, CreatedAt: orderTime,
		Sort: s.nextSort(ctx, "cards", bson.M{"boardId": eq(boardID), "listId": eq(listID), "swimlaneId": eq(swimlane)})}
	if reference != "" {
		card.Description += tr(lang, msg("billing-reference")) + ": " + reference + "\n"
	}
	amount, currency, _ := strings.Cut(total, " ")
	_, method := shopMethod(shopPaymentMethods(settings), "link")
	_, paypalMethod := shopMethod(shopPaymentMethods(settings), "paypal")
	receipt.Wallets = shopWallets(settings)
	for _, wallet := range receipt.Wallets {
		card.Description += "\n    " + wallet.link(currency, amount, receipt.Issuer, id) + "\n"
	}
	receipt.UPI = shopUPILink(settings, currency, amount, id)
	paypal := shopPayPalURL(strOf(paypalMethod["user"]), amount, currency)
	payment := shopPaymentURL(strOf(method["url"]), amount, currency, id, reference)
	for _, option := range []struct{ label, url string }{
		{tr(lang, msg("billing-method-link")), payment},
		{tr(lang, msg("billing-method-upi")), receipt.UPI},
		{tr(lang, msg("billing-method-paypal")), paypal},
	} {
		if option.url != "" {
			var details strings.Builder
			details.WriteByte('\n')
			writeShopOrderText(&details, option.label)
			details.WriteByte('\n')
			writeShopOrderText(&details, option.url)
			details.WriteByte('\n')
			card.Description += details.String()
		}
	}
	_, sepa := shopMethod(shopPaymentMethods(settings), "sepa")
	sepaPayload := shopSEPAPayload(sepa, amount, currency, id, reference)
	if payee := shopSwishPayee(settings, currency); payee != "" && amount != "0.00" {
		receipt.SwishImage = shopPaymentImage("C" + payee + ";" + amount + ";" + id + ";0")
	}
	if currency == "BRL" && amount != "0.00" {
		_, pix := shopMethod(shopPaymentMethods(settings), "pix")
		receipt.PixImage = shopPaymentImage(shopPixPayload(pix, amount, id))
	}
	if currency == "EUR" {
		_, fi := shopMethod(shopPaymentMethods(settings), "fi-bank")
		receipt.FinnishCode = shopFinnishCode(normalizeShopBankCode(strOf(fi["iban"])), amount, reference, strOf(settings["referenceType"]))
		receipt.FinnishImage = shopFinnishImage(receipt.FinnishCode)
	}
	_, swiss := shopMethod(shopPaymentMethods(settings), "swiss-qr")
	swissPayload, qrr := shopSwissPayload(swiss, currency, amount, reference, id)
	receipt.SwissImage = shopPaymentImage(swissPayload)
	if qrr != "" {
		receipt.SwissReference = qrr
		card.Description += "QRR: " + receipt.SwissReference + "\n"
	}
	if info, payload := shopRegionalPayment(settings, currency, amount, id, reference, card.CreatedAt); amount != "0.00" && amount != "0" && payload != "" {
		receipt.RegionalLabel = tr(lang, info.Label)
		receipt.RegionalImage = shopPaymentImage(payload)
	}
	receipt.SEPAImage = shopPaymentImage(sepaPayload)
	receipt.Reference = reference
	receipt.Payment, receipt.PaymentLabel = payment, strOf(method["label"])
	receipt.PayPal, receipt.Instructions = paypal, instructions
	record.Billing = shopOrderBilling{
		ReverseCharge: receipt.ReverseCharge,
		Terms:         receipt.Terms,
		Country:       receipt.IssuerContact["billingIssuerCountry"], Email: receipt.IssuerContact["billingIssuerEmail"],
		Phone: receipt.IssuerContact["billingIssuerPhone"], Website: receipt.IssuerContact["billingIssuerWebsite"],
		IssuerName: receipt.Issuer, BusinessID: receipt.IssuerBusinessID, VATID: receipt.IssuerVATID,
		Address: receipt.IssuerAddress, Footer: receipt.Footer,
		Reference: reference, PaymentLink: payment, PayPalLink: paypal, SEPAPayload: sepaPayload, Instructions: instructions,
	}
	record.Lines = make([]shopOrderLine, 0, len(lines))
	for _, line := range lines {
		savedLine := shopOrderLine{
			CardID: line.ID, Title: line.Title, SKU: line.SKU, Quantity: line.Quantity,
			UnitMinor: line.UnitMinor, LineMinor: line.LineMinor,
		}
		if line.StockTracked {
			savedLine.StockFieldID = strOf(settings["stockFieldId"])
		}
		record.Lines = append(record.Lines, savedLine)
	}
	record.InvoiceLines = shopInvoiceLines(record.Lines, record.NetMinor)
	invoice, err := s.shopInvoice(ctx, shop.ID, boardID, strOf(settings["updatedBy"]), id, name, record)
	if err != nil {
		http.Error(w, "Order unavailable", http.StatusConflict)
		return
	}
	if invoice != nil {
		record.InvoiceID = strOf(invoice["_id"])
		record.InvoiceNumber = strOf(invoice["number"])
		receipt.InvoiceNumber = record.InvoiceNumber
		card.Description += tr(lang, msg("billing-invoice")) + ": " + record.InvoiceNumber + "\n"
	}
	order := struct {
		Card      `bson:",inline"`
		Reference string          `bson:"shopPaymentReference"`
		Receipt   shopReceipt     `bson:"shopReceipt"`
		Digest    string          `bson:"shopSubmissionDigest"`
		Order     shopOrderRecord `bson:"shopOrder"`
	}{card, reference, receipt, shopSubmissionDigest(r, u), record}
	err = s.insertShopOrder(ctx, shop.ID, settings, lines, order, invoice)
	if errors.Is(err, errShopChanged) || errors.Is(err, mongo.ErrNoDocuments) {
		http.Error(w, "Order unavailable", http.StatusConflict)
		return
	}
	created := err == nil
	if mongo.IsDuplicateKeyError(err) {
		if s.replayShopReceipt(w, r, shop, u) {
			return
		}
		http.Error(w, "Order already submitted", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "Could not save order", http.StatusServiceUnavailable)
		return
	}
	if created && settings["confirmationEmail"] != false {
		shopName := strOf(settings["title"])
		if shopName == "" {
			shopName = shop.Title
		}
		shopName = strings.Join(strings.Fields(shopName), " ")
		subject := strings.NewReplacer("__number__", id, "__shop__", shopName).Replace(tr(lang, msg("shop-email-subject")))
		var message strings.Builder
		fmt.Fprintln(&message, strings.ReplaceAll(tr(lang, msg("shop-order-placed")), "__number__", id))
		for _, line := range lines {
			fmt.Fprintf(&message, "%s × %d — %s\n", line.Title, line.Quantity, line.Total)
		}
		if receipt.InvoiceNumber != "" {
			fmt.Fprintln(&message, tr(lang, msg("billing-invoice")), receipt.InvoiceNumber)
		}
		if receipt.Issuer != "" {
			fmt.Fprintln(&message, tr(lang, msg("billing-issuer"))+":", receipt.Issuer)
		}
		if receipt.IssuerBusinessID != "" {
			fmt.Fprintln(&message, tr(lang, msg("billing-business-id"))+":", receipt.IssuerBusinessID)
		}
		if receipt.IssuerVATID != "" {
			fmt.Fprintln(&message, tr(lang, msg("billing-vat-id"))+":", receipt.IssuerVATID)
		}
		if receipt.IssuerAddress != "" {
			fmt.Fprintln(&message, tr(lang, msg("billing-address"))+":")
			fmt.Fprintln(&message, receipt.IssuerAddress)
		}
		for _, field := range issuerContactFields {
			if value := receipt.IssuerContact[field.Key]; value != "" {
				fmt.Fprintln(&message, tr(lang, field.Label)+":", value)
			}
		}
		receipt.writeTerms(&message, lang)
		receipt.writeTotals(&message, lang)
		if receipt.SwissReference != "" {
			fmt.Fprintln(&message, "QRR:", receipt.SwissReference)
		}
		if reference != "" {
			fmt.Fprintln(&message, tr(lang, msg("billing-reference")), reference)
		}
		for _, method := range instructions {
			fmt.Fprintln(&message, method.Label)
			if method.Name != "" {
				fmt.Fprintln(&message, method.Name)
			}
			fmt.Fprintln(&message, method.Details)
		}
		if payment != "" {
			label := strOf(method["label"])
			if label == "" {
				label = tr(lang, msg("shop-email-pay"))
			}
			fmt.Fprintln(&message, label, payment)
		}
		for _, wallet := range receipt.Wallets {
			fmt.Fprintln(&message, tr(lang, "billing-method-"+wallet.Kind), wallet.link(currency, amount, receipt.Issuer, id))
		}
		if receipt.UPI != "" {
			fmt.Fprintln(&message, tr(lang, msg("billing-method-upi")), receipt.UPI)
		}
		if paypal != "" {
			fmt.Fprintln(&message, tr(lang, msg("billing-method-paypal")), paypal)
		}
		if receipt.Footer != "" {
			fmt.Fprintln(&message)
			fmt.Fprintln(&message, receipt.Footer)
		}
		if err := s.sendMail(ctx, r.Host, mailMessage{To: []string{email}, Subject: subject, Text: message.String()}); err != nil && !errors.Is(err, errNoMail) {
			s.log.Warn("Shop confirmation delivery failed", "order", id)
		}
	}
	s.hub.publishFrom(boardID, "board-changed", "")
	setShopCartCookie(w, r, shop.ID, "", -1)
	s.showShopReceipt(w, r, shop, u, id, receipt)
}

func (s *Server) shopOrderSwimlane(ctx context.Context, boardID, listID string) (string, error) {
	var list List
	if err := s.db.Collection("lists").FindOne(ctx, bson.M{
		"_id": eq(listID), "boardId": eq(boardID), "archived": bson.M{"$ne": true}, "deletedAt": nil,
	}).Decode(&list); err != nil {
		return "", err
	}
	filter := bson.M{"boardId": eq(boardID), "archived": bson.M{"$ne": true}, "deletedAt": nil}
	if list.SwimlaneID != "" {
		filter["_id"] = eq(list.SwimlaneID)
	}
	var lane Swimlane
	if err := s.db.Collection("swimlanes").FindOne(ctx, filter).Decode(&lane); err != nil {
		return "", err
	}
	if lane.ID == "" {
		return "", errors.New("no order swimlane")
	}
	return lane.ID, nil
}
