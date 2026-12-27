package api

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Rocket-Rescue-Node/credentials"
	"github.com/Rocket-Rescue-Node/rescue-api/database"
	"github.com/Rocket-Rescue-Node/rescue-api/models"
	"github.com/Rocket-Rescue-Node/rescue-api/services"
	"github.com/Rocket-Rescue-Node/rescue-proxy/metrics"
	"go.uber.org/zap"
)

func newTestRouter(t *testing.T) http.Handler {
	t.Helper()

	db, err := database.Open("file:" + t.Name() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	if _, err := metrics.Init(t.Name()); err != nil {
		_ = db.Close()
		t.Fatalf("metrics.Init: %v", err)
	}

	logger := zap.NewNop()
	svc := services.NewService(&services.ServiceConfig{
		DB:                   db,
		CM:                   credentials.NewCredentialManager([]byte("test")),
		Nodes:                models.NewNodeRegistry(services.NodeRegistryMaxAge),
		WithdrawalAddresses:  models.NewNodeRegistry(services.NodeRegistryMaxAge),
		Logger:               logger,
		EnableSoloValidators: true,
	})
	if err := svc.Init(); err != nil {
		_ = db.Close()
		metrics.Deinit()
		t.Fatalf("svc.Init: %v", err)
	}
	t.Cleanup(func() {
		svc.Deinit()
		_ = db.Close()
		metrics.Deinit()
	})

	return NewAPIRouter("/rescue/v1/", svc, []string{"http://localhost:8080"}, logger)
}

func TestRequestValidationAndNoPanic(t *testing.T) {
	router := newTestRouter(t)

	validBody := `{"address":"0x0000000000000000000000000000000000000001","msg":"Rescue Node 1700000000","sig":"0x01"}`
	oversizedBody := validBody + strings.Repeat(" ", 2049-len(validBody))

	for _, tc := range []struct {
		name, path, body string
		wantStatus       int
	}{
		{"valid json reaches auth", "/rescue/v1/credentials", validBody, http.StatusUnauthorized},
		{"oversized body", "/rescue/v1/credentials", oversizedBody, http.StatusRequestEntityTooLarge},
		{"null body solo", "/rescue/v1/credentials?operator_type=solo", `null`, http.StatusBadRequest},
		{"array body", "/rescue/v1/credentials", `[]`, http.StatusBadRequest},
		{"malformed address", "/rescue/v1/credentials", `{"address":"not-hex","msg":"Rescue Node 1700000000","sig":"0x01"}`, http.StatusBadRequest},
		{"unknown field", "/rescue/v1/credentials", `{"address":"0x0000000000000000000000000000000000000001","msg":"Rescue Node 1700000000","sig":"0x01","extra":true}`, http.StatusBadRequest},
		{"duplicate key", "/rescue/v1/credentials", `{"address":"0x0000000000000000000000000000000000000001","address":"0x0000000000000000000000000000000000000002","msg":"Rescue Node 1700000000","sig":"0x01"}`, http.StatusBadRequest},
		{"case-mismatched key", "/rescue/v1/credentials", `{"ADDRESS":"0x0000000000000000000000000000000000000001","msg":"Rescue Node 1700000000","sig":"0x01"}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			header := rec.Result().Header
			if rec.Code != tc.wantStatus || header.Get("Cache-Control") != "no-store" {
				t.Fatalf("got status=%d Cache-Control=%q, want %d / no-store", rec.Code, header.Get("Cache-Control"), tc.wantStatus)
			}
		})
	}
}

func TestRouteMethodsAndOptions(t *testing.T) {
	router := newTestRouter(t)

	for _, tc := range []struct {
		method, path, wantAllow, wantCache string
		wantCode                           int
	}{
		{http.MethodGet, "/rescue/v1/credentials", "POST, OPTIONS", "no-store", http.StatusMethodNotAllowed},
		{http.MethodOptions, "/rescue/v1/credentials/", "POST, OPTIONS", "no-store", http.StatusNoContent},
		{http.MethodGet, "/rescue/v1/credentials/extra", "", "", http.StatusNotFound},
		{http.MethodHead, "/rescue/v1/info", "GET, POST, OPTIONS", "no-store", http.StatusMethodNotAllowed},
		{http.MethodPost, "/rescue/v1/stats", "GET, OPTIONS", "", http.StatusMethodNotAllowed},
		{http.MethodGet, "/rescue/v1/stats", "", "", http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		header := rec.Result().Header
		if rec.Code != tc.wantCode || header.Get("Allow") != tc.wantAllow || header.Get("Cache-Control") != tc.wantCache {
			t.Fatalf("%s %s: got (%d, Allow=%q, Cache=%q), want (%d, %q, %q)",
				tc.method, tc.path, rec.Code, header.Get("Allow"), header.Get("Cache-Control"),
				tc.wantCode, tc.wantAllow, tc.wantCache)
		}
	}

	// Browser CORS preflight still works with our custom OPTIONS/no-store wrapper.
	req := httptest.NewRequest(http.MethodOptions, "/rescue/v1/credentials", nil)
	req.Header.Set("Origin", "http://localhost:8080")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	header := rec.Result().Header
	if rec.Code != http.StatusNoContent || header.Get("Access-Control-Allow-Origin") != "http://localhost:8080" || header.Get("Cache-Control") != "no-store" {
		t.Fatalf("preflight: code=%d allowOrigin=%q cache=%q", rec.Code, header.Get("Access-Control-Allow-Origin"), header.Get("Cache-Control"))
	}
}

func TestJSONHandlerInternalError(t *testing.T) {
	ar := apiRouter{logger: zap.NewNop()}
	h := ar.jsonHandler(func(*http.Request) (int, any, error) {
		return http.StatusCreated, "partial result", errors.New("private detail")
	})
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/", nil))
	var body map[string]any
	if err := jsonv2.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusInternalServerError || len(body) != 1 || body["error"] != "internal server error" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}
