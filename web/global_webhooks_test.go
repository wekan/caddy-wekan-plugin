package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestGlobalWebhookManagement(t *testing.T) {
	realLookup := lookupHost
	t.Cleanup(func() { lookupHost = realLookup })
	lookupHost = func(context.Context, string) ([]string, error) { return []string{"93.184.216.34"}, nil }

	w := newTestWeKan(t)
	ctx := context.Background()
	admin := w.seedUser(t, "site", "pw")
	w.seedUser(t, "member", "pw")
	if _, err := w.db.Collection("users").UpdateOne(ctx, bson.M{"_id": admin.ID}, bson.M{"$set": bson.M{"isAdmin": true}}); err != nil {
		t.Fatal(err)
	}
	siteToken, memberToken := login(t, w, "site"), login(t, w, "member")
	site, member := w.client(t), w.client(t)
	body(t, w.signIn(t, site, "site", "pw"))
	body(t, w.signIn(t, member, "member", "pw"))
	page := w.srv.URL + "/admin/settings/global-webhooks"
	base := w.srv.URL + "/api/admin/webhooks"
	payload := `{"url":"https://hooks.example/global","title":"Site activity","token":"example-private-token"}`
	if status := call(t, "POST", base, memberToken, payload, nil); status != http.StatusForbidden {
		t.Fatalf("member write status: %d", status)
	}
	if res, _ := get(t, member, page); res.StatusCode != http.StatusNotFound {
		t.Fatalf("member page status: %d", res.StatusCode)
	}
	var created struct {
		ID string `json:"_id"`
	}
	if status := call(t, "POST", base, siteToken, payload, &created); status != http.StatusOK || created.ID == "" {
		t.Fatalf("global creation status: %d", status)
	}
	if status := call(t, "PUT", base+"/"+created.ID, siteToken, `{"title":"Updated global activity"}`, nil); status != http.StatusOK {
		t.Fatalf("global edit status: %d", status)
	}
	if res, html := get(t, site, page); res.StatusCode != http.StatusOK ||
		!strings.Contains(html, "Updated global activity") || strings.Contains(html, "example-private-token") {
		t.Fatal("expected the global webhook form without its stored token")
	}
	if _, err := w.db.Collection("settings").UpdateOne(ctx, bson.M{}, bson.M{"$set": bson.M{"webhooksDisabled": false}}, options.UpdateOne().SetUpsert(true)); err != nil {
		t.Fatal(err)
	}
	internalForm := url.Values{"hosts": {"Node-Red.Lan:01880, node-red.lan:1880\n[fd00:0::3]:443"}}
	if res, _ := post(t, member, page+"/internal", internalForm); res.StatusCode != http.StatusNotFound {
		t.Fatalf("member changed internal destinations: %d", res.StatusCode)
	}
	if res, _ := post(t, site, page+"/internal", internalForm); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("save internal destinations: %d", res.StatusCode)
	}
	internalForm.Set("hosts", "valid.lan, https://not-a-host.example/path")
	if res, _ := post(t, site, page+"/internal", internalForm); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("accepted a URL as an internal host: %d", res.StatusCode)
	}
	hosts, err := w.s.readWebhookInternalHosts(ctx)
	if err != nil || strings.Join(hosts, ",") != "node-red.lan:1880,[fd00::3]:443" {
		t.Fatalf("internal allowlist: %v, %v", hosts, err)
	}
	if res, body := get(t, site, page); res.StatusCode != http.StatusOK || !strings.Contains(body, "node-red.lan:1880") {
		t.Fatalf("internal destinations missing on reload: %d", res.StatusCode)
	}
	accountForm := url.Values{"url": {"https://hooks.example/accounts"}, "token": {"account-secret-fixture"},
		"onLogin": {"1"}, "fields": {"email", "authMethod", "password"}}
	if res, _ := post(t, member, page+"/account", accountForm); res.StatusCode != http.StatusNotFound {
		t.Fatalf("member changed account webhook: %d", res.StatusCode)
	}
	if res, _ := post(t, site, page+"/account", accountForm); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("save account webhook: %d", res.StatusCode)
	}
	accountForm.Del("token")
	if res, _ := post(t, site, page+"/account", accountForm); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("edit account webhook: %d", res.StatusCode)
	}
	account, err := w.s.readAccountWebhook(ctx)
	if err != nil || !account.OnLogin || account.OnRegister || strings.Join(account.Fields, ",") != "email,authMethod" ||
		account.Token != "account-secret-fixture" {
		t.Fatalf("unexpected account webhook settings: %v", err)
	}
	if res, html := get(t, site, page); res.StatusCode != http.StatusOK ||
		!strings.Contains(html, "https://hooks.example/accounts") || strings.Contains(html, "account-secret-fixture") {
		t.Fatalf("account form omitted settings or exposed its token: %d", res.StatusCode)
	}
	accountForm.Set("url", "file:///tmp/account")
	if res, _ := post(t, site, page+"/account", accountForm); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("accepted a non-HTTP account webhook: %d", res.StatusCode)
	}
	adminNotifications := w.srv.URL + "/admin/notifications"
	if html := getBody(t, site, adminNotifications); !strings.Contains(html, "js-global-webhooks") {
		t.Fatal("expected navigation to Global Webhooks")
	}
	if _, err := w.db.Collection("settings").UpdateOne(ctx, bson.M{}, bson.M{"$set": bson.M{"webhooksDisabled": true}}, options.UpdateOne().SetUpsert(true)); err != nil {
		t.Fatal(err)
	}
	if res, _ := get(t, site, page); res.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled page status: %d", res.StatusCode)
	}
	for endpoint, form := range map[string]url.Values{
		"account":  {"url": {"https://changed.example/accounts"}, "token": {"different"}},
		"internal": {"hosts": {"different.example"}},
	} {
		if res, page := post(t, site, page+"/"+endpoint, form); res.StatusCode != http.StatusForbidden ||
			!strings.Contains(page, "webhooks-disabled") {
			t.Fatalf("disabled %s settings write: %d", endpoint, res.StatusCode)
		}
	}
	unchanged, err := w.s.readAccountWebhook(ctx)
	if err != nil || unchanged.URL != account.URL || unchanged.Token != account.Token {
		t.Fatal("disabled account webhook edit changed stored settings")
	}
	unchangedHosts, err := w.s.readWebhookInternalHosts(ctx)
	if err != nil || strings.Join(unchangedHosts, ",") != strings.Join(hosts, ",") {
		t.Fatal("disabled internal destinations edit changed stored settings")
	}
	if html := getBody(t, site, adminNotifications); strings.Contains(html, "js-global-webhooks") {
		t.Fatal("Global Webhooks navigation should be hidden")
	}
	if status := call(t, "PUT", base+"/"+created.ID, siteToken, `{"enabled":false}`, nil); status != http.StatusForbidden {
		t.Fatalf("disabled edit status: %d", status)
	}
	if status := call(t, "DELETE", base+"/"+created.ID, siteToken, "", nil); status != http.StatusOK {
		t.Fatalf("cleanup status: %d", status)
	}
}

func TestInternalWebhookDelivery(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	sink := newWebhookSink(t)
	target, err := url.Parse(sink.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	hook := bson.M{"_id": "internal", "url": sink.srv.URL + "/events"}
	configure := func(hosts []string) {
		t.Helper()
		if _, err := w.db.Collection("settings").UpdateOne(ctx, bson.M{},
			bson.M{"$set": bson.M{"webhookInternalHosts": hosts}}, options.UpdateOne().SetUpsert(true)); err != nil {
			t.Fatal(err)
		}
	}
	configure([]string{target.Host})
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	if reason := w.s.validateWebhookURL(ctx, sink.srv.URL); reason != "" {
		t.Fatal(reason)
	}
	if err := w.s.deliverWebhook(ctx, hook, []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	redirect := bson.M{"_id": "redirect", "url": sink.srv.URL + "/redirect"}
	if err := w.s.deliverWebhook(ctx, redirect, []byte("{}")); err == nil || len(sink.bodies("/target")) != 0 {
		t.Fatal("deliveries to internal destinations must also refuse redirects")
	}
	other, _ := url.Parse("http://" + target.Hostname() + ":1")
	if w.s.webhookInternalDestination(ctx, other) {
		t.Fatal("another port matched an explicit host and port")
	}
	configure([]string{})
	if w.s.validateWebhookURL(ctx, sink.srv.URL) == "" || w.s.deliverWebhook(ctx, hook, []byte("{}")) == nil {
		t.Fatal("removing the destination must restore the public-network policy")
	}
	if got := len(sink.bodies("/events")); got != 1 {
		t.Fatalf("want one delivery, got %d", got)
	}
}

func TestAccountWebhookDelivery(t *testing.T) {
	oldLoopback := webhookAllowLoopbackForTests
	webhookAllowLoopbackForTests = true
	t.Cleanup(func() { webhookAllowLoopbackForTests = oldLoopback })
	w := newTestWeKan(t)
	w.seedUser(t, "accountfixture", "example-password")
	type event struct {
		Token string
		Body  map[string]string
	}
	events := make(chan event, 8)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		events <- event{r.Header.Get("X-Wekan-Token"), body}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()
	settings := w.db.Collection("settings")
	ctx := context.Background()
	if _, err := settings.UpdateOne(ctx, bson.M{}, bson.M{"$set": bson.M{
		"webhooksDisabled": false, "accountWebhook": accountWebhook{
			URL: receiver.URL, Token: "test-event-token", OnLogin: true, OnRegister: true,
		},
	}}, options.UpdateOne().SetUpsert(true)); err != nil {
		t.Fatal(err)
	}
	c := w.client(t)
	w.signIn(t, c, "accountfixture", "example-password")
	select {
	case got := <-events:
		if got.Token != "test-event-token" || got.Body["event"] != "login" ||
			got.Body["username"] != "accountfixture" || got.Body["at"] == "" || len(got.Body) != 3 {
			t.Fatalf("login payload: %v", got.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("login webhook was not delivered")
	}
	if _, err := settings.UpdateOne(ctx, bson.M{}, bson.M{"$set": bson.M{
		"accountWebhook.fields": bson.A{"email", "authMethod"}, "accountWebhook.onLogin": false,
	}}); err != nil {
		t.Fatal(err)
	}
	if res, _ := post(t, c, w.srv.URL+"/sign-up", url.Values{
		"username": {"newfixture"}, "email": {"fixture@example.test"},
		"password": {"example-password"}, "password2": {"example-password"},
	}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("signup failed: %d", res.StatusCode)
	}
	select {
	case got := <-events:
		if got.Body["event"] != "register" || got.Body["email"] != "fixture@example.test" ||
			got.Body["authMethod"] != "password" || len(got.Body) != 5 {
			t.Fatalf("signup payload: %v", got.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("signup webhook was not delivered")
	}
}
