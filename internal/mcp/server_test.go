//go:build fts5

package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pieteams/piekbs/internal/kb"
)

func TestWithProtocolVersion(t *testing.T) {
	// Create a test handler
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Wrap the middleware (now a no-op that returns the handler directly)
	wrappedHandler := withProtocolVersion(handler)

	// Test 1: no version header (should pass)
	req := httptest.NewRequest("POST", "/mcp", nil)
	rec := httptest.NewRecorder()
	wrappedHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}

	// Test 2: correct version (should pass)
	req = httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	rec = httptest.NewRecorder()
	wrappedHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}

	// Test 3: any version header (should pass; negotiation is handled by the SDK)
	req = httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Set("MCP-Protocol-Version", "2024-11-05")
	rec = httptest.NewRecorder()
	wrappedHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}
}

func TestWithAuth(t *testing.T) {
	// Create a test handler
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Wrap the middleware
	wrappedHandler := withAuth("test-key", handler)

	// Test 1: no header (should return 401)
	req := httptest.NewRequest("POST", "/mcp", nil)
	rec := httptest.NewRecorder()
	wrappedHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", rec.Code)
	}

	// Test 2: correct Authorization: Bearer (should pass)
	req = httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rec = httptest.NewRecorder()
	wrappedHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}

	// Test 3: correct x-api-key (should pass, compatibility)
	req = httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Set("x-api-key", "test-key")
	rec = httptest.NewRecorder()
	wrappedHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}

	// Test 4: wrong token (should return 401)
	req = httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Set("Authorization", "Bearer wrong-key")
	rec = httptest.NewRecorder()
	wrappedHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", rec.Code)
	}
}

func TestMCPIntegration(t *testing.T) {
	// Create a temp dir
	dir := t.TempDir()
	t.Cleanup(kb.CloseGlobalDB)

	// Initialize the database
	if _, err := kb.GlobalDB(dir); err != nil {
		t.Fatalf("GlobalDB failed: %v", err)
	}

	// Create a test server
	mux := http.NewServeMux()
	RegisterRoutes(mux, dir)

	// Valid JSON-RPC request body
	validJSONRPC := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1.0.0"}}}`

	// Test 1: no header (should pass)
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(validJSONRPC))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}

	// Test 2: correct protocol version (should pass)
	req = httptest.NewRequest("POST", "/mcp", strings.NewReader(validJSONRPC))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}

	// Test 3: arbitrary protocol version header (should pass; negotiation is handled by the SDK)
	req = httptest.NewRequest("POST", "/mcp", strings.NewReader(validJSONRPC))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2024-11-05")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}
}
