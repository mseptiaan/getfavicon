package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// MockClient implementation
type MockClient struct {
	DoFunc func(req *http.Request) (*http.Response, error)
}

func (m *MockClient) Do(req *http.Request) (*http.Response, error) {
	if m.DoFunc != nil {
		return m.DoFunc(req)
	}
	return nil, errors.New("mock client not implemented")
}

func TestHandler_ValidURL_Found(t *testing.T) {
	// Case: Root favicon fails (404), HTML fetch works, Icon found.
	htmlContent := `<html><head><link rel="icon" href="/custom/icon.png"></head><body></body></html>`
	iconContent := []byte{0x89, 0x50, 0x4E, 0x47} // Fake PNG header

	mockClient := &MockClient{
		DoFunc: func(req *http.Request) (*http.Response, error) {
			// 1. Root favicon attempt
			if req.URL.String() == "http://example.com/favicon.ico" {
				return &http.Response{
					StatusCode: 404,
					Body:       io.NopCloser(strings.NewReader("Not Found")),
				}, nil
			}
			// 2. HTML Page attempt
			if req.URL.String() == "http://example.com" {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(htmlContent)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}
			// 3. Icon Fetch from HTML link
			if req.URL.String() == "http://example.com/custom/icon.png" {
				header := make(http.Header)
				header.Set("Content-Type", "image/png")
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewReader(iconContent)),
					Header:     header,
				}, nil
			}
			return nil, errors.New("not found: " + req.URL.String())
		},
	}

	svc := NewService(mockClient)
	req := httptest.NewRequest("GET", "/icon?url=http://example.com", nil)
	w := httptest.NewRecorder()

	svc.Handler(w, req)

	resp := w.Result()
	if resp.StatusCode != 200 {
		t.Errorf("Expected 200, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(body, iconContent) {
		t.Errorf("Expected icon content, got %v", body)
	}
	if resp.Header.Get("Content-Type") != "image/png" {
		t.Errorf("Expected Content-Type image/png, got %s", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Cache-Control") != "public, max-age=1209600" {
		t.Errorf("Expected Cache-Control header")
	}

	// Verify Cache
	if _, found := svc.cache.Get("http://example.com"); !found {
		t.Error("Expected result to be cached")
	}
}

func TestHandler_ValidURL_RootFaviconFirst(t *testing.T) {
	// Case: Root favicon exists. HTML should NOT be fetched.
	iconContent := []byte{0xCA, 0xFE, 0xBA, 0xBE}

	mockClient := &MockClient{
		DoFunc: func(req *http.Request) (*http.Response, error) {
			// 1. Root favicon attempt - SUCCESS
			if req.URL.String() == "http://example.com/favicon.ico" {
				header := make(http.Header)
				header.Set("Content-Type", "image/x-icon")
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewReader(iconContent)),
					Header:     header,
				}, nil
			}
			// HTML page should NOT be called
			if req.URL.String() == "http://example.com" {
				t.Error("HTML page fetched when root favicon should have been found")
				return nil, errors.New("should not fetch html")
			}
			return nil, errors.New("not found")
		},
	}

	svc := NewService(mockClient)
	req := httptest.NewRequest("GET", "/icon?url=http://example.com", nil)
	w := httptest.NewRecorder()

	svc.Handler(w, req)

	resp := w.Result()
	if resp.StatusCode != 200 {
		t.Errorf("Expected 200, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(body, iconContent) {
		t.Errorf("Expected root favicon content")
	}
}

func TestHandler_Unreachable_Fallback(t *testing.T) {
	// Case: Network errors on all attempts
	mockClient := &MockClient{
		DoFunc: func(req *http.Request) (*http.Response, error) {
			return nil, errors.New("network error")
		},
	}

	svc := NewService(mockClient)
	req := httptest.NewRequest("GET", "/icon?url=http://down.com", nil)
	w := httptest.NewRecorder()

	svc.Handler(w, req)

	resp := w.Result()
	if resp.StatusCode != 200 {
		t.Errorf("Expected 200, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(body, fallbackImage) {
		t.Errorf("Expected fallback image")
	}
}

func TestHandler_HTMLParseError_Fallback(t *testing.T) {
	// Case: Root favicon fails, HTML is fetched but parsing/fetching icon fails
	mockClient := &MockClient{
		DoFunc: func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "http://example.com/favicon.ico" {
				return &http.Response{
					StatusCode: 404,
					Body:       io.NopCloser(strings.NewReader("Not Found")),
				}, nil
			}
			if req.URL.String() == "http://example.com" {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader("<html></html>")), // No links
				}, nil
			}
			return nil, errors.New("not found")
		},
	}

	svc := NewService(mockClient)
	req := httptest.NewRequest("GET", "/icon?url=http://example.com", nil)
	w := httptest.NewRecorder()

	svc.Handler(w, req)

	resp := w.Result()
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(body, fallbackImage) {
		t.Errorf("Expected fallback image when all else fails")
	}
}

func TestHandler_CacheLogic(t *testing.T) {
	callCount := 0
	mockClient := &MockClient{
		DoFunc: func(req *http.Request) (*http.Response, error) {
			callCount++
			// Root favicon fails
			if req.URL.String() == "http://cached.com/favicon.ico" {
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			// HTML page
			if req.URL.String() == "http://cached.com" {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader("<html><link rel='icon' href='i.png'></html>")),
					Request:    req,
				}, nil
			}
			// Image
			if req.URL.String() == "http://cached.com/i.png" {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewReader([]byte("DATA"))),
					Header:     http.Header{"Content-Type": []string{"image/png"}},
				}, nil
			}
			return nil, errors.New("err")
		},
	}

	svc := NewService(mockClient)

	// 1st Request
	req1 := httptest.NewRequest("GET", "/icon?url=http://cached.com", nil)
	w1 := httptest.NewRecorder()
	svc.Handler(w1, req1)

	if callCount == 0 {
		t.Error("Expected network calls on first request")
	}
	initialCalls := callCount

	// 2nd Request
	req2 := httptest.NewRequest("GET", "/icon?url=http://cached.com", nil)
	w2 := httptest.NewRecorder()
	svc.Handler(w2, req2)

	if callCount != initialCalls {
		t.Error("Expected no new network calls on second request due to cache")
	}
}

func TestHandler_InvalidInput(t *testing.T) {
	svc := NewService(&MockClient{})

	// Empty URL
	req := httptest.NewRequest("GET", "/icon?url=", nil)
	w := httptest.NewRecorder()
	svc.Handler(w, req)
	if !bytes.Equal(w.Body.Bytes(), fallbackImage) {
		t.Error("Expected fallback for empty url")
	}

	// Bad URL scheme
	req2 := httptest.NewRequest("GET", "/icon?url=ftp://foo", nil)
	w2 := httptest.NewRecorder()
	svc.Handler(w2, req2)
	if !bytes.Equal(w2.Body.Bytes(), fallbackImage) {
		t.Error("Expected fallback for bad scheme")
	}

	// Malformed URL
	req3 := httptest.NewRequest("GET", "/icon?url=://bad", nil)
	w3 := httptest.NewRecorder()
	svc.Handler(w3, req3)
	if !bytes.Equal(w3.Body.Bytes(), fallbackImage) {
		t.Error("Expected fallback for malformed url")
	}
}

func TestCache_Expiration(t *testing.T) {
	c := NewCache()
	c.Set("key", []byte("data"), "text/plain")

	// Manually expire it
	c.mu.Lock()
	c.items["key"] = CacheItem{
		Data: []byte("data"),
		ExpiresAt: time.Now().Add(-1 * time.Hour),
	}
	c.mu.Unlock()

	_, found := c.Get("key")
	if found {
		t.Error("Expected item to be expired and not found")
	}

	// Give goroutine time to delete
	time.Sleep(10 * time.Millisecond)

	c.mu.RLock()
	_, exists := c.items["key"]
	c.mu.RUnlock()
	if exists {
		t.Error("Expected item to be deleted from map")
	}
}

func TestFindFaviconURLInHTML(t *testing.T) {
	tests := []struct {
		html     string
		expected string
	}{
		{`<link rel="icon" href="a.png">`, "a.png"},
		{`<link rel="shortcut icon" href="b.png">`, "b.png"},
		{`<link href="c.png" rel="icon">`, "c.png"},
		{`<LINK REL="ICON" HREF="d.png">`, "d.png"},
		{`<head><link rel="icon" href="e.png"></head>`, "e.png"},
		{`<link rel="stylesheet" href="style.css"><link rel="icon" href="f.png">`, "f.png"},
		{`<link rel="icon" href="http://site.com/g.png">`, "http://site.com/g.png"},
		{`<link rel = "icon" href = "h.png">`, "h.png"}, // Whitespace test
	}

	for _, tc := range tests {
		got := findFaviconURLInHTML(tc.html)
		if got != tc.expected {
			t.Errorf("findFaviconURLInHTML(%q) = %q; want %q", tc.html, got, tc.expected)
		}
	}
}

func TestFetchImage_Errors(t *testing.T) {
	mockClient := &MockClient{
		DoFunc: func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "http://fail.com" {
				return &http.Response{
					StatusCode: 500,
					Body: io.NopCloser(strings.NewReader("")),
				}, nil
			}
			if req.URL.String() == "http://empty.com" {
				return &http.Response{
					StatusCode: 200,
					Body: io.NopCloser(strings.NewReader("")),
				}, nil
			}
			return nil, nil
		},
	}
	svc := NewService(mockClient)

	_, _, err := svc.fetchImage("http://fail.com")
	if err == nil {
		t.Error("Expected error on 500")
	}

	_, _, err = svc.fetchImage("http://empty.com")
	if err == nil {
		t.Error("Expected error on empty body")
	}

	// Bad URL
	_, _, err = svc.fetchImage(":%")
	if err == nil {
		t.Error("Expected error on bad URL")
	}
}

// ErrorReader mocks io.Reader that returns error
type ErrorReader struct{}

func (e *ErrorReader) Read(p []byte) (n int, err error) {
	return 0, errors.New("read error")
}
func (e *ErrorReader) Close() error { return nil }

func TestFetchFavicon_ReadBodyError(t *testing.T) {
	// Tests the path where reading HTML body fails
	mockClient := &MockClient{
		DoFunc: func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "http://example.com/favicon.ico" {
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			// Fail reading body of HTML page
			if req.URL.String() == "http://example.com" {
				return &http.Response{
					StatusCode: 200,
					Body:       &ErrorReader{},
				}, nil
			}
			return nil, errors.New("fallback reached")
		},
	}
	svc := NewService(mockClient)

	u, _ := url.Parse("http://example.com")
	_, _, err := svc.fetchFavicon(u)

	if err == nil || err.Error() != "read error" {
		t.Errorf("Expected fetchFavicon to return read error, got %v", err)
	}
}

func TestResolveURL_Error(t *testing.T) {
	// Tests path where resolveURL fails inside fetchFavicon
	mockClient := &MockClient{
		DoFunc: func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "http://example.com/favicon.ico" {
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			if req.URL.String() == "http://example.com" {
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`<link rel="icon" href=":%">`)),
					Request:    req,
				}, nil
			}
			return nil, nil
		},
	}
	svc := NewService(mockClient)

	u, _ := url.Parse("http://example.com")
	_, _, err := svc.fetchFavicon(u)

	if err == nil || err.Error() != "favicon not found" {
		t.Errorf("Expected fetchFavicon to return not found (since resolve failed), got %v", err)
	}
}
