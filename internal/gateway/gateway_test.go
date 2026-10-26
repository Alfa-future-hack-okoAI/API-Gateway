package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type capturedRequest struct {
	method   string
	uri      string
	remote   string
	headers  http.Header
	trailers http.Header
	body     []byte
}

type captureHandler func(http.ResponseWriter, *http.Request, capturedRequest)

func captureServer(t *testing.T, handler captureHandler) (*httptest.Server, <-chan capturedRequest) {
	t.Helper()
	captured := make(chan capturedRequest, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		request := capturedRequest{
			method:   r.Method,
			uri:      r.RequestURI,
			remote:   r.RemoteAddr,
			headers:  r.Header.Clone(),
			trailers: r.Trailer.Clone(),
			body:     body,
		}
		captured <- request
		handler(w, r, request)
	}))
	t.Cleanup(server.Close)
	return server, captured
}

func testGateway(t *testing.T, accountURL, businessImpactURL, insightURL string, configure func(*Config)) *Gateway {
	t.Helper()
	cfg := Config{
		ListenAddr:            ":8088",
		AccountURL:            accountURL,
		BusinessImpactURL:     businessImpactURL,
		InsightURL:            insightURL,
		AllowedOrigins:        []string{"http://localhost:5173"},
		MaxBodyBytes:          defaultMaxBodyBytes,
		ConnectTimeout:        time.Second,
		AccountTimeout:        2 * time.Second,
		BusinessImpactTimeout: 2 * time.Second,
		InsightTimeout:        2 * time.Second,
	}
	if configure != nil {
		configure(&cfg)
	}
	gateway, err := NewGateway(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	t.Cleanup(gateway.Close)
	return gateway
}

func respondJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func takeCaptured(t *testing.T, requests <-chan capturedRequest) capturedRequest {
	t.Helper()
	select {
	case request := <-requests:
		return request
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for upstream request")
		return capturedRequest{}
	}
}

func TestSourceRouteInventoryAndMethodsAreForwarded(t *testing.T) {
	account, accountRequests := captureServer(t, func(w http.ResponseWriter, _ *http.Request, request capturedRequest) {
		respondJSON(w, request)
	})
	bi, biRequests := captureServer(t, func(w http.ResponseWriter, _ *http.Request, request capturedRequest) {
		respondJSON(w, request)
	})
	insight, insightRequests := captureServer(t, func(w http.ResponseWriter, _ *http.Request, request capturedRequest) {
		respondJSON(w, request)
	})
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)

	accountRoutes := []struct{ method, path string }{
		{http.MethodGet, "/api/account-service/health"},
		{http.MethodGet, "/api/account-service/ready"},
		{http.MethodGet, "/api/account-service/auth/users"},
		{http.MethodPost, "/api/account-service/auth/login"},
		{http.MethodPost, "/api/account-service/auth/refresh"},
		{http.MethodGet, "/api/account-service/users/me"},
		{http.MethodGet, "/api/account-service/users/profile"},
		{http.MethodGet, "/api/account-service/companies"},
		{http.MethodGet, "/api/account-service/companies/7"},
		{http.MethodPatch, "/api/account-service/companies/7"},
		{http.MethodGet, "/api/account-service/companies/7/context"},
		{http.MethodGet, "/api/account-service/companies/7/payments/summary"},
		{http.MethodGet, "/api/account-service/companies/7/counterparties"},
		{http.MethodGet, "/api/account-service/companies/7/documents"},
		{http.MethodGet, "/api/account-service/companies/7/documents/bank/2025"},
		{http.MethodPut, "/api/account-service/companies/7/documents/bank/2025"},
		{http.MethodPost, "/api/account-service/companies/7/ai-preparations"},
		{http.MethodGet, "/api/account-service/companies/7/ai-preparations/550e8400-e29b-41d4-a716-446655440000"},
	}
	biRoutes := []struct{ method, path string }{
		{http.MethodGet, "/api/business-impact-service/v1/news"},
		{http.MethodGet, "/api/business-impact-service/v1/news/550e8400-e29b-41d4-a716-446655440000"},
		{http.MethodGet, "/api/business-impact-service/v1/cards/card-1"},
		{http.MethodGet, "/api/business-impact-service/v1/analyses/550e8400-e29b-41d4-a716-446655440000"},
		{http.MethodGet, "/api/business-impact-service/v1/companies/550e8400-e29b-41d4-a716-446655440000/contexts/v1"},
		{http.MethodGet, "/api/business-impact-service/v1/feed?company_id=550e8400-e29b-41d4-a716-446655440000"},
		{http.MethodGet, "/api/business-impact-service/v1/summary?company_id=550e8400-e29b-41d4-a716-446655440000"},
		{http.MethodGet, "/api/business-impact-service/v1/analyses/550e8400-e29b-41d4-a716-446655440000/sync"},
		{http.MethodPost, "/api/business-impact-service/v1/analyses/550e8400-e29b-41d4-a716-446655440000/sync/retry"},
		{http.MethodGet, "/api/business-impact-service/v1/companies/550e8400-e29b-41d4-a716-446655440000/profile"},
	}
	for _, route := range append(accountRoutes, biRoutes...) {
		body := strings.NewReader(`{"refresh_token":"refresh-opaque"}`)
		request := httptest.NewRequest(route.method, route.path, body)
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		gateway.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s %s returned %d: %s", route.method, route.path, recorder.Code, recorder.Body.String())
		}
		var received capturedRequest
		if strings.HasPrefix(route.path, accountPrefix) {
			received = takeCaptured(t, accountRequests)
			if received.uri != request.URL.RequestURI() {
				t.Errorf("Account path changed: got %q want %q", received.uri, request.URL.RequestURI())
			}
		} else {
			received = takeCaptured(t, biRequests)
			want := strings.TrimPrefix(request.URL.RequestURI(), businessImpactPrefix)
			if received.uri != want {
				t.Errorf("BI prefix mapping: got %q want %q", received.uri, want)
			}
		}
		if received.method != route.method {
			t.Errorf("method changed: got %s want %s", received.method, route.method)
		}
		if route.method == http.MethodPost || route.method == http.MethodPut || route.method == http.MethodPatch {
			if string(received.body) != `{"refresh_token":"refresh-opaque"}` {
				t.Errorf("body changed for %s %s: %q", route.method, route.path, received.body)
			}
		}
	}

	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
		request := httptest.NewRequest(method, "/api/insight-service/v1/chat?trace=%2Fvalue", strings.NewReader("payload"))
		recorder := httptest.NewRecorder()
		gateway.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("Insight %s returned %d", method, recorder.Code)
		}
		received := takeCaptured(t, insightRequests)
		if received.method != method || received.uri != "/v1/chat?trace=%2Fvalue" {
			t.Errorf("Insight mapping got %s %q", received.method, received.uri)
		}
	}
}

func TestQueryEscapingAndRequestHeadersArePreserved(t *testing.T) {
	account, requests := captureServer(t, func(w http.ResponseWriter, _ *http.Request, request capturedRequest) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="account"`)
		w.Header().Set("Content-Disposition", `attachment; filename="report.pdf"`)
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("ETag", `"source-v1"`)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(request.body))
	})
	bi, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	insight, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)

	body := `{"refresh_token":"opaque-refresh"}`
	request := httptest.NewRequest(http.MethodPost, "/api/account-service/auth/refresh?next=%2Ffeed&empty=", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer exact.token.value")
	request.Header.Set("Idempotency-Key", "550e8400-e29b-41d4-a716-446655440000")
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	received := takeCaptured(t, requests)
	if received.uri != "/api/account-service/auth/refresh?next=%2Ffeed&empty=" {
		t.Fatalf("raw query changed: %q", received.uri)
	}
	if string(received.body) != body || received.headers.Get("Authorization") != "Bearer exact.token.value" ||
		received.headers.Get("Idempotency-Key") != "550e8400-e29b-41d4-a716-446655440000" ||
		received.headers.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("request body or auth headers changed: %+v", received)
	}
	if recorder.Code != http.StatusUnauthorized || recorder.Header().Get("WWW-Authenticate") != `Bearer realm="account"` ||
		recorder.Header().Get("Content-Disposition") != `attachment; filename="report.pdf"` ||
		recorder.Header().Get("Cache-Control") != "private, no-store" || recorder.Header().Get("ETag") != `"source-v1"` {
		t.Fatalf("response contract changed: status=%d headers=%v", recorder.Code, recorder.Header())
	}
}

func TestOpaqueRawQuerySurvivesReverseProxyRewrite(t *testing.T) {
	account, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) {
		w.WriteHeader(http.StatusOK)
	})
	bi, requests := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	insight, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)

	const rawQuery = "opaque=a;b&tag=x%2Fy&tag=%2B&other=%zz"
	request := httptest.NewRequest(http.MethodGet, "/api/business-impact-service/v1/feed", nil)
	request.URL.RawQuery = rawQuery
	request.RequestURI = request.URL.Path + "?" + rawQuery
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("proxy returned %d: %s", recorder.Code, recorder.Body.String())
	}
	received := takeCaptured(t, requests)
	if received.uri != "/v1/feed?"+rawQuery {
		t.Fatalf("upstream raw query changed: got %q want %q", received.uri, "/v1/feed?"+rawQuery)
	}
}

func TestPrefixLookalikesDoNotReachUpstreams(t *testing.T) {
	var calls atomic.Int32
	makeServer := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
	}
	account, bi, insight := makeServer(), makeServer(), makeServer()
	defer account.Close()
	defer bi.Close()
	defer insight.Close()
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)
	for _, path := range []string{
		"/api/account-service-extra/users/me",
		"/api/business-impact-serviceX/v1/news",
		"/api/insight-service-v1/chat",
	} {
		recorder := httptest.NewRecorder()
		gateway.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusNotFound {
			t.Errorf("%s returned %d, expected 404", path, recorder.Code)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("lookalike prefixes reached upstreams %d times", calls.Load())
	}
}

func TestUnsafeAndAbsoluteRequestTargetsAreRejected(t *testing.T) {
	var calls atomic.Int32
	account, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	bi, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	insight, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)
	for _, target := range []string{
		"/api/account-service/%2e%2e/private",
		"/api/account-service/%252e%252e/private",
		"/api/account-service/%2fprivate",
		"/api/account-service/%5cprivate",
		"/api/account-service//auth/login",
		"/api//account-service/users/me",
		"//internal.example/api/account-service/users/me",
		"http://internal.example/api/account-service/users/me",
	} {
		request := &http.Request{
			Method:     http.MethodGet,
			URL:        &url.URL{Path: "/api/account-service/users/me"},
			Header:     make(http.Header),
			Body:       http.NoBody,
			RequestURI: target,
			RemoteAddr: "203.0.113.9:4567",
		}
		recorder := httptest.NewRecorder()
		gateway.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("target %q returned %d, expected 400", target, recorder.Code)
		}
	}
	absoluteURLRequest := &http.Request{
		Method: http.MethodGet,
		URL:    &url.URL{Scheme: "http", Host: "external.example", Path: "/api/account-service/users/me"},
		Header: make(http.Header), Body: http.NoBody, RequestURI: "/api/account-service/users/me",
	}
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, absoluteURLRequest)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("absolute URL request returned %d", recorder.Code)
	}
	if calls.Load() != 0 {
		t.Fatalf("unsafe request reached upstream %d times", calls.Load())
	}
}

func TestDuplicateAuthorizationAndForgedIdentityHeadersAreRejectedOrStripped(t *testing.T) {
	account, requests := captureServer(t, func(w http.ResponseWriter, _ *http.Request, request capturedRequest) {
		respondJSON(w, map[string]any{
			"headers":  request.headers,
			"trailers": request.trailers,
			"remote":   request.remote,
		})
	})
	bi, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	insight, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)

	duplicate := httptest.NewRequest(http.MethodGet, "/api/account-service/users/me", nil)
	duplicate.Header["Authorization"] = []string{"Bearer first", "Bearer second"}
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, duplicate)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("duplicate Authorization returned %d", recorder.Code)
	}

	request := httptest.NewRequest(http.MethodPost, "/api/account-service/auth/refresh", strings.NewReader("{}"))
	request.RemoteAddr = "203.0.113.91:8123"
	request.Header.Set("Authorization", "Bearer unchanged")
	request.Header.Set("X-Service-Key", "forged-service-key")
	request.Header.Set("X-User-ID", "forged-user")
	request.Header.Set("X-Role", "admin")
	request.Header.Set("Forwarded", "for=198.51.100.2;proto=https")
	request.Header.Set("X-Forwarded-For", "198.51.100.2")
	request.Header.Set("X-Forwarded-Host", "spoof.example")
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-Whatever", "forged")
	request.Header.Set("Connection", "X-Service-Key, X-User-ID")
	request.Header.Set("Trailer", "X-Service-Key, X-Role")
	request.Trailer = http.Header{"X-Service-Key": {"trailer-key"}, "X-Role": {"trailer-role"}}
	recorder = httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("forwarded request returned %d: %s", recorder.Code, recorder.Body.String())
	}
	upstreamRequest := takeCaptured(t, requests)
	for _, name := range []string{"X-Service-Key", "X-User-ID", "X-Role", "Forwarded", "X-Forwarded-Whatever"} {
		if upstreamRequest.headers.Get(name) != "" {
			t.Errorf("spoofed %s reached upstream: %q", name, upstreamRequest.headers.Get(name))
		}
	}
	if got := upstreamRequest.headers.Get("Authorization"); got != "Bearer unchanged" {
		t.Errorf("Authorization changed: %q", got)
	}
	if got := upstreamRequest.headers.Get("X-Forwarded-For"); got != "203.0.113.91" {
		t.Errorf("X-Forwarded-For was not rebuilt from peer: %q", got)
	}
	if got := upstreamRequest.headers.Get("X-Forwarded-Host"); got != "example.com" {
		t.Errorf("X-Forwarded-Host was not rebuilt from request: %q", got)
	}
	if got := upstreamRequest.headers.Get("X-Forwarded-Proto"); got != "http" {
		t.Errorf("X-Forwarded-Proto was not rebuilt from connection: %q", got)
	}
	if upstreamRequest.trailers.Get("X-Service-Key") != "" || upstreamRequest.trailers.Get("X-Role") != "" {
		t.Errorf("spoofed identity trailers reached upstream: %v", upstreamRequest.trailers)
	}
}

func TestCORSExactOriginAndPreflightHeaders(t *testing.T) {
	account, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	bi, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	insight, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)

	request := httptest.NewRequest(http.MethodOptions, "/api/account-service/auth/refresh", nil)
	request.Header.Set("Origin", "http://localhost:5173")
	request.Header.Set("Access-Control-Request-Method", "POST")
	request.Header.Set("Access-Control-Request-Headers", "authorization, content-type, idempotency-key, x-request-id")
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent || recorder.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" ||
		!strings.Contains(recorder.Header().Get("Access-Control-Allow-Headers"), "Idempotency-Key") ||
		!strings.Contains(recorder.Header().Get("Access-Control-Expose-Headers"), "Content-Disposition") ||
		!strings.Contains(recorder.Header().Get("Access-Control-Expose-Headers"), "X-Conversation-ID") {
		t.Fatalf("allowed preflight failed: status=%d headers=%v", recorder.Code, recorder.Header())
	}
	if recorder.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatal("gateway must not allow credentials")
	}

	request = httptest.NewRequest(http.MethodOptions, "/api/account-service/auth/refresh", nil)
	request.Header.Set("Origin", "https://attacker.invalid")
	request.Header.Set("Access-Control-Request-Method", "POST")
	recorder = httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden || recorder.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("disallowed origin was accepted: status=%d headers=%v", recorder.Code, recorder.Header())
	}

	request = httptest.NewRequest(http.MethodOptions, "/api/business-impact-service/v1/feed", nil)
	request.Header.Set("Origin", "http://localhost:5173")
	request.Header.Set("Access-Control-Request-Method", "POST")
	request.Header.Set("Access-Control-Request-Headers", "x-service-key")
	recorder = httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("disallowed preflight header returned %d", recorder.Code)
	}
}

func TestPDFUploadOver20MiBAcceptsMultipartAndChunkedOverflowReturns413(t *testing.T) {
	account, requests := captureServer(t, func(w http.ResponseWriter, r *http.Request, request capturedRequest) {
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/form-data" {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		reader := multipart.NewReader(bytes.NewReader(request.body), params["boundary"])
		part, err := reader.NextPart()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		count, err := io.Copy(io.Discard, part)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		respondJSON(w, map[string]int64{"pdf_bytes": count})
	})
	bi, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	insight, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, func(cfg *Config) { cfg.MaxBodyBytes = 25 << 20 })

	var body bytes.Buffer
	multipartWriter := multipart.NewWriter(&body)
	part, err := multipartWriter.CreateFormFile("document", "report-2025.pdf")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("%PDF-1.7\n"))
	_, _ = part.Write(bytes.Repeat([]byte("p"), 21<<20))
	_, _ = part.Write([]byte("\n%%EOF\n"))
	if err := multipartWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if body.Len() <= 20<<20 || int64(body.Len()) >= 25<<20 {
		t.Fatalf("fixture body size is %d", body.Len())
	}
	request := httptest.NewRequest(http.MethodPut, "/api/account-service/companies/7/documents/bank/2025", bytes.NewReader(body.Bytes()))
	request.Header.Set("Content-Type", multipartWriter.FormDataContentType())
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("large PDF upload returned %d: %s", recorder.Code, recorder.Body.String())
	}
	received := takeCaptured(t, requests)
	if int64(len(received.body)) != int64(body.Len()) {
		t.Fatalf("multipart body truncated: got %d want %d", len(received.body), body.Len())
	}

	limited := testGateway(t, account.URL, bi.URL, insight.URL, func(cfg *Config) { cfg.MaxBodyBytes = 16 })
	request = httptest.NewRequest(http.MethodPost, "/api/account-service/auth/refresh", strings.NewReader(strings.Repeat("x", 64)))
	request.ContentLength = -1
	request.TransferEncoding = []string{"chunked"}
	recorder = httptest.NewRecorder()
	limited.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked over-limit upload returned %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestPDFResponseStreamsAndPreservesDownloadHeaders(t *testing.T) {
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `attachment; filename="analysis.pdf"`)
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("ETag", `"pdf-v3"`)
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("%PDF-1.7\nfirst chunk\n"))
		w.(http.Flusher).Flush()
		_, _ = w.Write(bytes.Repeat([]byte("p"), 2<<20))
		_, _ = w.Write([]byte("\n%%EOF\n"))
	}))
	t.Cleanup(account.Close)
	bi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(bi.Close)
	insight := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(insight.Close)
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)

	request := httptest.NewRequest(http.MethodGet, "/api/account-service/companies/7/documents/bank/2025", nil)
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusPartialContent || !recorder.Flushed || !strings.HasPrefix(recorder.Body.String(), "%PDF-1.7") ||
		recorder.Header().Get("Content-Disposition") != `attachment; filename="analysis.pdf"` ||
		recorder.Header().Get("Cache-Control") != "private, no-store" || recorder.Header().Get("ETag") != `"pdf-v3"` ||
		recorder.Header().Get("Content-Type") != "application/pdf" {
		t.Fatalf("PDF response did not stream/preserve headers: status=%d flushed=%v headers=%v", recorder.Code, recorder.Flushed, recorder.Header())
	}
}

func TestUpstreamStatusRedirectsAndFailures(t *testing.T) {
	bi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/redirect":
			w.Header().Set("Location", "http://"+r.Host+"/v1/news?next=1")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/v1/external-redirect":
			w.Header().Set("Location", "https://outside.example/login")
			w.WriteHeader(http.StatusFound)
		case "/v1/unauthorized":
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(bi.Close)
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(account.Close)
	insight := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(insight.Close)
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)

	request := httptest.NewRequest(http.MethodGet, "/api/business-impact-service/v1/redirect", nil)
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusTemporaryRedirect || recorder.Header().Get("Location") != "/api/business-impact-service/v1/news?next=1" {
		t.Fatalf("known upstream redirect not rewritten: status=%d location=%q", recorder.Code, recorder.Header().Get("Location"))
	}
	request = httptest.NewRequest(http.MethodGet, "/api/business-impact-service/v1/external-redirect", nil)
	recorder = httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusFound || recorder.Header().Get("Location") != "https://outside.example/login" {
		t.Fatalf("external redirect changed: status=%d location=%q", recorder.Code, recorder.Header().Get("Location"))
	}
	request = httptest.NewRequest(http.MethodGet, "/api/business-impact-service/v1/unauthorized", nil)
	recorder = httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized || recorder.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("upstream 401 contract changed: status=%d headers=%v", recorder.Code, recorder.Header())
	}

	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	closedURL := closed.URL
	closed.Close()
	badGateway := testGateway(t, closedURL, bi.URL, insight.URL, nil)
	recorder = httptest.NewRecorder()
	badGateway.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/account-service/health", nil))
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("unavailable upstream returned %d, expected 502", recorder.Code)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(slow.Close)
	timed := testGateway(t, slow.URL, bi.URL, insight.URL, func(cfg *Config) { cfg.AccountTimeout = 30 * time.Millisecond })
	recorder = httptest.NewRecorder()
	timed.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/account-service/health", nil))
	if recorder.Code != http.StatusGatewayTimeout {
		t.Fatalf("timed out upstream returned %d, expected 504", recorder.Code)
	}
}

func TestOpenAPIDocsUseExternalPrefixesAndLeaveAccountDocsUntouched(t *testing.T) {
	openAPI := `{"openapi":"3.0.0","servers":[{"url":"/v1"}],"paths":{"/v1/feed":{"get":{}}}}`
	account, accountRequests := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, openAPI)
	})
	bi, biRequests := captureServer(t, func(w http.ResponseWriter, r *http.Request, _ capturedRequest) {
		if r.URL.Path != "/openapi.json" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, openAPI)
	})
	insight, insightRequests := captureServer(t, func(w http.ResponseWriter, r *http.Request, _ capturedRequest) {
		if r.URL.Path != "/openapi.json" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, openAPI)
	})
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)

	for _, test := range []struct {
		path       string
		requests   <-chan capturedRequest
		wantServer string
	}{
		{"/api/business-impact-service/openapi.json", biRequests, businessImpactPrefix},
		{"/api/insight-service/openapi.json", insightRequests, insightPrefix},
	} {
		recorder := httptest.NewRecorder()
		gateway.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, test.path, nil))
		captured := takeCaptured(t, test.requests)
		if captured.uri != "/openapi.json" {
			t.Errorf("spec proxy path changed: %q", captured.uri)
		}
		var document struct {
			Servers []struct {
				URL string `json:"url"`
			} `json:"servers"`
			Paths map[string]json.RawMessage `json:"paths"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &document); err != nil {
			t.Fatal(err)
		}
		if len(document.Servers) != 1 || document.Servers[0].URL != test.wantServer {
			t.Errorf("OpenAPI servers = %+v, want %s", document.Servers, test.wantServer)
		}
		if _, ok := document.Paths["/v1/feed"]; !ok {
			t.Errorf("OpenAPI paths were modified: %v", document.Paths)
		}
	}

	for _, test := range []struct {
		path string
		want string
	}{
		{businessImpactPrefix + "/docs", businessImpactPrefix + "/openapi.json"},
		{businessImpactPrefix + "/redoc", businessImpactPrefix + "/openapi.json"},
		{insightPrefix + "/docs", insightPrefix + "/openapi.json"},
		{insightPrefix + "/redoc", insightPrefix + "/openapi.json"},
	} {
		recorder := httptest.NewRecorder()
		gateway.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, test.path, nil))
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), test.want) ||
			!strings.Contains(recorder.Body.String(), "cdn.jsdelivr.net") {
			t.Errorf("docs UI %s missing external spec URL or CDN disclosure", test.path)
		}
	}

	accountPath := accountPrefix + "/openapi.json"
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, accountPath, nil))
	_ = takeCaptured(t, accountRequests)
	if recorder.Body.String() != openAPI {
		t.Fatalf("Account OpenAPI was modified: %s", recorder.Body.String())
	}
}

func TestOpenAPIFailureStatusAndOversizeAreHandled(t *testing.T) {
	bi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/openapi.json" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"detail":"offline"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(bi.Close)
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(account.Close)
	insight := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(insight.Close)
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, businessImpactPrefix+"/openapi.json", nil))
	if recorder.Code != http.StatusServiceUnavailable || recorder.Body.String() != `{"detail":"offline"}` {
		t.Fatalf("OpenAPI upstream error changed: status=%d body=%s", recorder.Code, recorder.Body.String())
	}

	large := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/openapi.json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"openapi":"3.0.0","paths":{}}`+strings.Repeat(" ", maxOpenAPISpecBytes))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(large.Close)
	largeGateway := testGateway(t, account.URL, large.URL, insight.URL, nil)
	recorder = httptest.NewRecorder()
	largeGateway.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, businessImpactPrefix+"/openapi.json", nil))
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("oversized OpenAPI spec returned %d, expected safe gateway error", recorder.Code)
	}
}

func TestOpenAPINullIsRejectedAndHeadRemainsBodyless(t *testing.T) {
	bi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/openapi.json" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "42")
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = io.WriteString(w, "null")
	}))
	t.Cleanup(bi.Close)
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(fast.Close)
	gateway := testGateway(t, fast.URL, bi.URL, fast.URL, nil)
	public := httptest.NewServer(gateway)
	t.Cleanup(public.Close)

	response, err := http.Head(public.URL + businessImpactPrefix + "/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD OpenAPI should stay successful and bodyless: status=%d body=%q", response.StatusCode, body)
	}

	response, err = http.Get(public.URL + businessImpactPrefix + "/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusBadGateway {
		t.Fatalf("OpenAPI null document returned %d, expected safe 502", response.StatusCode)
	}
}

func TestGatewayOwnsCORSForUpstreamAndLocalErrors(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Access-Control-Allow-Headers", "X-Service-Key")
		w.Header().Add("Vary", "Accept-Encoding, Origin, origin")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(fast.Close)
	gateway := testGateway(t, upstream.URL, fast.URL, fast.URL, func(cfg *Config) { cfg.MaxBodyBytes = 8 })

	request := httptest.NewRequest(http.MethodGet, "/api/account-service/health", nil)
	request.Header.Set("Origin", "http://localhost:5173")
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || recorder.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" ||
		recorder.Header().Get("Access-Control-Allow-Credentials") != "" || recorder.Header().Get("Access-Control-Allow-Headers") != "" {
		t.Fatalf("gateway did not own allowed-origin CORS: status=%d headers=%v", recorder.Code, recorder.Header())
	}
	if varyCount(recorder.Header(), "Origin") != 1 || !strings.Contains(recorder.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary must preserve upstream tokens and include Origin once: %v", recorder.Header().Values("Vary"))
	}

	request = httptest.NewRequest(http.MethodGet, "/api/account-service/health", nil)
	request.Header.Set("Origin", "https://blocked.invalid")
	recorder = httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Header().Get("Access-Control-Allow-Origin") != "" || recorder.Header().Get("Access-Control-Allow-Credentials") != "" ||
		varyCount(recorder.Header(), "Origin") != 1 {
		t.Fatalf("upstream CORS leaked to denied origin: %v", recorder.Header())
	}

	request = httptest.NewRequest(http.MethodPost, "/api/account-service/auth/refresh", strings.NewReader(strings.Repeat("x", 9)))
	request.Header.Set("Origin", "http://localhost:5173")
	recorder = httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusRequestEntityTooLarge || recorder.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" {
		t.Fatalf("local 413 omitted allowed CORS: status=%d headers=%v", recorder.Code, recorder.Header())
	}

	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	closedURL := closed.URL
	closed.Close()
	badGateway := testGateway(t, closedURL, fast.URL, fast.URL, nil)
	request = httptest.NewRequest(http.MethodGet, "/api/account-service/health", nil)
	request.Header.Set("Origin", "http://localhost:5173")
	recorder = httptest.NewRecorder()
	badGateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadGateway || recorder.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" {
		t.Fatalf("local 502 omitted allowed CORS: status=%d headers=%v", recorder.Code, recorder.Header())
	}
}

func varyCount(headers http.Header, wanted string) int {
	count := 0
	for _, value := range headers.Values("Vary") {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), wanted) {
				count++
			}
		}
	}
	return count
}

func TestReadinessReportsUpstreamAvailabilityAndHealthzIsLiveness(t *testing.T) {
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/account-service/ready" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(account.Close)
	bi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ready" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(bi.Close)
	insight := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(insight.Close)
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)

	ready := httptest.NewRecorder()
	gateway.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusServiceUnavailable || !strings.Contains(ready.Body.String(), `"account-service":"ready"`) ||
		!strings.Contains(ready.Body.String(), `"insight-service":"unavailable"`) {
		t.Fatalf("readiness result was unexpected: %d %s", ready.Code, ready.Body.String())
	}
	live := httptest.NewRecorder()
	gateway.ServeHTTP(live, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if live.Code != http.StatusOK {
		t.Fatalf("liveness must not depend on upstreams, got %d", live.Code)
	}
}

func TestLocalhostGatewaySmokeWithSyntheticServices(t *testing.T) {
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/account-service/users/me" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer synthetic-user-token" {
			http.Error(w, "missing authorization", http.StatusUnauthorized)
			return
		}
		respondJSON(w, map[string]string{"service": "account", "status": "ok"})
	}))
	t.Cleanup(account.Close)
	bi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/feed" {
			http.NotFound(w, r)
			return
		}
		respondJSON(w, map[string]string{"service": "business-impact", "status": "ok"})
	}))
	t.Cleanup(bi.Close)
	insight := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/summary" {
			http.NotFound(w, r)
			return
		}
		respondJSON(w, map[string]string{"service": "insight", "status": "ok"})
	}))
	t.Cleanup(insight.Close)
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)
	public := httptest.NewServer(gateway)
	t.Cleanup(public.Close)

	checks := []struct {
		path string
		want string
		auth bool
	}{
		{"/api/account-service/users/me", "account", true},
		{"/api/business-impact-service/v1/feed", "business-impact", false},
		{"/api/insight-service/v1/summary", "insight", false},
	}
	for _, check := range checks {
		request, err := http.NewRequest(http.MethodGet, public.URL+check.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if check.auth {
			request.Header.Set("Authorization", "Bearer synthetic-user-token")
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatalf("GET %s: %v", check.path, err)
		}
		var payload map[string]string
		decodeErr := json.NewDecoder(response.Body).Decode(&payload)
		_ = response.Body.Close()
		if decodeErr != nil || response.StatusCode != http.StatusOK || payload["service"] != check.want {
			t.Fatalf("GET %s returned status=%d payload=%v decodeErr=%v", check.path, response.StatusCode, payload, decodeErr)
		}
	}
}

func TestMutationWithIdempotencyKeyIsNotReplayed(t *testing.T) {
	var posts, dials atomic.Int32
	idle := make(chan struct{}, 1)
	firstConnection := make(chan *dropOnWriteConn, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateIdle {
			select {
			case idle <- struct{}{}:
			default:
			}
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	gateway := testGateway(t, server.URL, server.URL, server.URL, nil)
	service := gateway.upstreams[serviceAccount]
	dialer := &net.Dialer{Timeout: time.Second}
	service.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			conn, err := dialer.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			wrapped := &dropOnWriteConn{Conn: conn}
			firstConnection <- wrapped
			return wrapped, nil
		}
		return dialer.DialContext(ctx, network, address)
	}

	warmup := httptest.NewRecorder()
	gateway.ServeHTTP(warmup, httptest.NewRequest(http.MethodGet, "/api/account-service/health", nil))
	if warmup.Code != http.StatusOK {
		t.Fatalf("warm-up request returned %d", warmup.Code)
	}
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("transport connection did not enter idle pool")
	}
	var firstConn *dropOnWriteConn
	select {
	case firstConn = <-firstConnection:
	case <-time.After(time.Second):
		t.Fatal("transport did not retain the first connection")
	}
	firstConn.dropNextWrite.Store(true)

	request := httptest.NewRequest(http.MethodPost, "/api/account-service/companies/7/ai-preparations", nil)
	request.Header.Set("Idempotency-Key", "550e8400-e29b-41d4-a716-446655440000")
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadGateway || dials.Load() != 1 || posts.Load() != 0 {
		t.Fatalf("dropped mutation was retried: status=%d dials=%d post_requests=%d", recorder.Code, dials.Load(), posts.Load())
	}
}

type dropOnWriteConn struct {
	net.Conn
	dropNextWrite atomic.Bool
}

func (conn *dropOnWriteConn) Write(data []byte) (int, error) {
	if conn.dropNextWrite.Swap(false) {
		remote := conn.Conn.RemoteAddr()
		_ = conn.Conn.Close()
		return 0, &net.OpError{Op: "write", Net: "tcp", Addr: remote, Err: syscall.ECONNRESET}
	}
	return conn.Conn.Write(data)
}

func TestConfigRejectsCredentialsWildcardAndUnsupportedSchemes(t *testing.T) {
	for _, raw := range []string{
		"ftp://localhost:8000",
		"http://user:pass@localhost:8000",
		"http://localhost:8000?target=elsewhere",
		"http://localhost:8000/#fragment",
		"http:///missing-host",
	} {
		if _, err := parseUpstreamURL(raw); err == nil {
			t.Errorf("accepted unsafe upstream URL %q", raw)
		}
	}
	for _, raw := range []string{"*", "https://*", "https://example.test/path", "https://user@example.test"} {
		if _, err := parseOrigin(raw); err == nil {
			t.Errorf("accepted invalid CORS origin %q", raw)
		}
	}
	if _, err := parseOrigin("https://app.example.test"); err != nil {
		t.Fatalf("valid exact origin rejected: %v", err)
	}
}

func TestRequestIDIsSanitizedAndGenerated(t *testing.T) {
	account, requests := captureServer(t, func(w http.ResponseWriter, _ *http.Request, request capturedRequest) {
		w.Header().Set("X-Seen-Request-ID", request.headers.Get("X-Request-ID"))
		w.WriteHeader(http.StatusOK)
	})
	bi, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	insight, _ := captureServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedRequest) { w.WriteHeader(http.StatusOK) })
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, nil)
	request := httptest.NewRequest(http.MethodGet, "/api/account-service/health", nil)
	request.Header.Set("X-Request-ID", "unsafe\r\nid")
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	received := takeCaptured(t, requests)
	if received.headers.Get("X-Request-ID") == "unsafe\r\nid" || received.headers.Get("X-Request-ID") == "" ||
		received.headers.Get("X-Request-ID") != recorder.Header().Get("X-Request-ID") {
		t.Fatalf("request ID was not safely replaced: response=%q upstream=%q", recorder.Header().Get("X-Request-ID"), received.headers.Get("X-Request-ID"))
	}
}

func TestRewriteLocationDoesNotConvertExternalDestination(t *testing.T) {
	target, _ := url.Parse("http://internal.example:8000")
	if got, ok := rewriteLocation("https://outside.example/path", target, serviceBusinessImpact); ok || got != "" {
		t.Fatalf("external absolute redirect should remain untouched, got %q", got)
	}
	if got, ok := rewriteLocation("http://internal.example:8000/v1/feed", target, serviceBusinessImpact); !ok || got != businessImpactPrefix+"/v1/feed" {
		t.Fatalf("known upstream redirect mapping got %q, %v", got, ok)
	}
}

func TestRequestBodyBoundReturns413BeforeForwardingKnownOversize(t *testing.T) {
	var calls atomic.Int32
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); w.WriteHeader(http.StatusOK) }))
	t.Cleanup(account.Close)
	bi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(bi.Close)
	insight := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(insight.Close)
	gateway := testGateway(t, account.URL, bi.URL, insight.URL, func(cfg *Config) { cfg.MaxBodyBytes = 8 })
	request := httptest.NewRequest(http.MethodPost, "/api/account-service/auth/refresh", strings.NewReader(strings.Repeat("x", 9)))
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusRequestEntityTooLarge || calls.Load() != 0 {
		t.Fatalf("known oversized request status=%d upstream calls=%d", recorder.Code, calls.Load())
	}
}

func TestReadinessHasBoundedDeadline(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(250 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(slow.Close)
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(fast.Close)
	gateway := testGateway(t, slow.URL, fast.URL, fast.URL, func(cfg *Config) { cfg.AccountTimeout = time.Second })
	request, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil).WithContext(request))
	if time.Since(start) > 2*time.Second || recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("readiness was not bounded: elapsed=%s status=%d", time.Since(start), recorder.Code)
	}
}

func TestProxyErrorDoesNotIncludeUpstreamAddress(t *testing.T) {
	closedListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := closedListener.Addr().String()
	_ = closedListener.Close()
	accountURL := "http://" + address
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(fast.Close)
	gateway := testGateway(t, accountURL, fast.URL, fast.URL, nil)
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/account-service/health", nil))
	if strings.Contains(recorder.Body.String(), address) {
		t.Fatalf("gateway error leaked upstream address: %s", recorder.Body.String())
	}
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status=%d", recorder.Code)
	}
}

func TestBodyLimitAtExactlyMaximumIsAccepted(t *testing.T) {
	account, requests := captureServer(t, func(w http.ResponseWriter, _ *http.Request, request capturedRequest) {
		_, _ = fmt.Fprint(w, len(request.body))
	})
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(fast.Close)
	gateway := testGateway(t, account.URL, fast.URL, fast.URL, func(cfg *Config) { cfg.MaxBodyBytes = 8 })
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/account-service/auth/refresh", strings.NewReader("12345678")))
	if recorder.Code != http.StatusOK || recorder.Body.String() != "8" {
		t.Fatalf("max-sized body failed: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	_ = takeCaptured(t, requests)
}
