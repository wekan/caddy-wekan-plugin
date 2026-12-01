package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestShopCartCookieScopeOnWriteAndClear(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		r := httptest.NewRequest(http.MethodGet, scheme+"://boards.example.test/b/shop/", nil)
		for _, age := range []int{3600, -1} {
			w := httptest.NewRecorder()
			setShopCartCookie(w, r, "shop", "", age)
			cookies := w.Result().Cookies()
			if len(cookies) != 1 {
				t.Fatalf("got %d cart cookies, want one", len(cookies))
			}
			c := cookies[0]
			if c.Name != shopCartCookie("shop") || c.Path != "/b/shop/" || c.MaxAge != age ||
				c.Secure != (scheme == "https") || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
				t.Fatalf("%s cart cookie at MaxAge %d: %+v", scheme, age, c)
			}
		}
	}
}
