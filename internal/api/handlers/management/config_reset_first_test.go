package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestResetFirstManagementRoutingStrategy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("config-version: 8\nrouting: {strategy: round-robin}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	const strategy = "/v0/management/routing/strategy"
	router.PUT(strategy, h.PutRoutingStrategy)
	router.GET(strategy, h.GetRoutingStrategy)
	router.PUT("/v8/management/config/*path", h.ConfigV8)
	router.GET("/v8/management/config/*path", h.ConfigV8)
	request := func(method, url, body string, want int) string {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, url, strings.NewReader(body)))
		if rec.Code != want {
			t.Fatalf("%s %s got %d %s, want %d", method, url, rec.Code, rec.Body, want)
		}
		return strings.TrimSpace(rec.Body.String())
	}
	request(http.MethodPut, strategy, `{"value":" RESET-FIRST "}`, http.StatusOK)
	request(http.MethodPut, strategy, `{"value":"invalid"}`, http.StatusBadRequest)
	if got := request(http.MethodGet, strategy, "", http.StatusOK); got != `{"strategy":"reset-first"}` {
		t.Fatalf("GET strategy = %s", got)
	}
	const v8 = "/v8/management/config/routing/strategy"
	if got := request(http.MethodGet, v8, "", http.StatusOK); got != `"reset-first"` {
		t.Fatalf("saved strategy = %s", got)
	}
	request(http.MethodPut, v8, `"round-robin"`, http.StatusOK)
	request(http.MethodPut, v8, `"reset-first"`, http.StatusOK)
	saved, err := config.LoadConfig(path)
	if err != nil || saved.Routing.Strategy != "reset-first" {
		t.Fatalf("reloading reset-first failed: %v", err)
	}
}
