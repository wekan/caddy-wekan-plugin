package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestHealthProbeWithDisconnectedDatabase(t *testing.T) {
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Disconnect(context.Background()); err != nil {
		t.Fatal(err)
	}

	s := &Server{db: client.Database("wekan")}
	response := httptest.NewRecorder()
	s.healthProbe(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Cache-Control") != "no-store" || response.Body.Len() != 0 {
		t.Fatalf("health probe returned status %d, headers %v, body %q", response.Code, response.Header(), response.Body.String())
	}
}
