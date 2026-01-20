package main

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"time"
)

// Constraints & Config
const (
	CacheTTL      = 14 * 24 * time.Hour
	ClientTimeout = 5 * time.Second
	MaxBodySize   = 1024 * 1024 // 1MB limit for HTML parsing
	MaxImageSize  = 5 * 1024 * 1024 // 5MB limit for images
)

// Fallback Image (14x14 Transparent PNG)
var fallbackImage []byte

func init() {
	img := image.NewRGBA(image.Rect(0, 0, 14, 14))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	fallbackImage = buf.Bytes()
}

// --- Caching ---

type CacheItem struct {
	Data        []byte
	ContentType string
	ExpiresAt   time.Time
}

type Cache struct {
	mu    sync.RWMutex
	items map[string]CacheItem
}

func NewCache() *Cache {
	return &Cache{
		items: make(map[string]CacheItem),
	}
}

func (c *Cache) Get(key string) (CacheItem, bool) {
	c.mu.RLock()
	item, ok := c.items[key]
	c.mu.RUnlock()
	if !ok {
		return CacheItem{}, false
	}
	if time.Now().After(item.ExpiresAt) {
		go c.Delete(key)
		return CacheItem{}, false
	}
	return item, true
}

func (c *Cache) Set(key string, data []byte, contentType string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[key] = CacheItem{
		Data:        data,
		ContentType: contentType,
		ExpiresAt:   time.Now().Add(CacheTTL),
	}
}

func (c *Cache) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.items, key)
}

// --- HTTP Client Interface for Mocking ---

type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// --- Service ---

type Service struct {
	client HTTPClient
	cache  *Cache
}

func NewService(client HTTPClient) *Service {
	return &Service{
		client: client,
		cache:  NewCache(),
	}
}

// Regex to find link tags.
var linkTagRe = regexp.MustCompile(`(?i)<link\s+[^>]+>`)
var relIconRe = regexp.MustCompile(`(?i)rel\s*=\s*["']?(?:shortcut\s+)?icon["']?`)
var hrefRe = regexp.MustCompile(`(?i)href\s*=\s*["']?([^"'\s>]+)["']?`)

func (s *Service) Handler(w http.ResponseWriter, r *http.Request) {
	targetURL := r.URL.Query().Get("url")

	// 1. Validation
	if targetURL == "" {
		s.serveFallback(w)
		return
	}
	parsedURL, err := url.ParseRequestURI(targetURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		s.serveFallback(w)
		return
	}

	// 2. Cache Check
	if item, found := s.cache.Get(targetURL); found {
		s.serveImage(w, item.Data, item.ContentType)
		return
	}

	// 3. Logic: Fetch
	data, contentType, err := s.fetchFavicon(parsedURL)
	if err != nil {
		s.serveFallback(w)
		return
	}

	// 4. Cache & Serve
	s.cache.Set(targetURL, data, contentType)
	s.serveImage(w, data, contentType)
}

func (s *Service) serveFallback(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=1209600")
	w.WriteHeader(http.StatusOK)
	w.Write(fallbackImage)
}

func (s *Service) serveImage(w http.ResponseWriter, data []byte, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=1209600")
	w.WriteHeader(http.StatusOK)
	w.Write(data)
}

func (s *Service) fetchFavicon(target *url.URL) ([]byte, string, error) {
	// A. Try root favicon first
	data, ctype, err := s.fetchRootFavicon(target)
	if err == nil {
		return data, ctype, nil
	}

	// B. If root favicon failed, Fetch HTML
	req, err := http.NewRequest("GET", target.String(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "FaviconProxy/1.0")

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("status not ok")
	}

	// Read Body (Limited)
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodySize))
	if err != nil {
		return nil, "", err
	}

	// Parse HTML
	bodyString := string(bodyBytes)
	iconURL := findFaviconURLInHTML(bodyString)

	// C. If found, fetch image
	if iconURL != "" {
		// Use the final URL (after redirects) to resolve relative paths
		baseURL := resp.Request.URL
		resolvedURL, err := resolveURL(baseURL, iconURL)
		if err == nil {
			data, ctype, err := s.fetchImage(resolvedURL)
			if err == nil {
				return data, ctype, nil
			}
		}
	}

	return nil, "", fmt.Errorf("favicon not found")
}

func (s *Service) fetchRootFavicon(target *url.URL) ([]byte, string, error) {
	faviconURL := target.Scheme + "://" + target.Host + "/favicon.ico"
	return s.fetchImage(faviconURL)
}

func (s *Service) fetchImage(urlStr string) ([]byte, string, error) {
	req, err := http.NewRequest("GET", urlStr, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "FaviconProxy/1.0")

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("status not ok")
	}

	ctype := resp.Header.Get("Content-Type")
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxImageSize))
	if err != nil {
		return nil, "", err
	}

	if len(data) == 0 {
		return nil, "", fmt.Errorf("empty body")
	}

	return data, ctype, nil
}

func findFaviconURLInHTML(html string) string {
	matches := linkTagRe.FindAllString(html, -1)
	for _, tag := range matches {
		if relIconRe.MatchString(tag) {
			hrefMatch := hrefRe.FindStringSubmatch(tag)
			if len(hrefMatch) > 1 {
				return hrefMatch[1]
			}
		}
	}
	return ""
}

func resolveURL(base *url.URL, ref string) (string, error) {
	u, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	return base.ResolveReference(u).String(), nil
}

// --- Main ---

func main() {
	client := &http.Client{
		Timeout: ClientTimeout,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}

	service := NewService(client)

	http.HandleFunc("/icon", service.Handler)

	// Start server on port 8080
	if err := http.ListenAndServe(":8080", nil); err != nil {
		panic(err)
	}
}
