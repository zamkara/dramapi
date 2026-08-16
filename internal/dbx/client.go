package dbx

import (
	"io"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"
)

const (
	BaseURL     = "https://www.dramabox.com"
	requestGap  = 120 * time.Millisecond
	httpTimeout = 20 * time.Second
)

var userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36"

// Client is a rate-limited, caching HTTP client for dramabox.com.
type Client struct {
	hc      *http.Client
	mu      sync.Mutex
	cache   map[string]*cacheEntry
	inflight map[string]*call
	lastReq time.Time
}

type cacheEntry struct {
	body []byte
	at   time.Time
	ttl  time.Duration
}

type call struct {
	done chan struct{}
	body []byte
	err  error
}

func NewClient() *Client {
	return &Client{
		hc: &http.Client{
			Timeout: httpTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return http.ErrUseLastResponse
				}
				return nil
			},
		},
		cache:    make(map[string]*cacheEntry),
		inflight: make(map[string]*call),
	}
}

// Get fetches a page with caching and single-flight dedup.
func (c *Client) Get(url string, ttl time.Duration) ([]byte, error) {
	c.mu.Lock()
	if e, ok := c.cache[url]; ok && time.Since(e.at) < ttl {
		body := e.body
		c.mu.Unlock()
		return body, nil
	}
	if ic, ok := c.inflight[url]; ok {
		c.mu.Unlock()
		<-ic.done
		return ic.body, ic.err
	}
	ic := &call{done: make(chan struct{})}
	c.inflight[url] = ic
	c.mu.Unlock()

	ic.body, ic.err = c.fetch(url)

	c.mu.Lock()
	delete(c.inflight, url)
	if ic.err == nil {
		c.cache[url] = &cacheEntry{body: ic.body, at: time.Now(), ttl: ttl}
	}
	c.mu.Unlock()
	close(ic.done)

	return ic.body, ic.err
}

func (c *Client) fetch(url string) ([]byte, error) {
	c.mu.Lock()
	wait := requestGap - time.Since(c.lastReq)
	c.lastReq = time.Now()
	c.mu.Unlock()
	if wait > 0 {
		time.Sleep(wait)
	}

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/json;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return nil, &StatusError{URL: url, Status: resp.StatusCode}
	}

	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

// StatusError reports a non-200 response.
type StatusError struct {
	URL    string
	Status int
}

func (e *StatusError) Error() string {
	return "dbx: " + e.URL + " -> HTTP " + strconv.Itoa(e.Status)
}

var nextDataRe = regexp.MustCompile(`(?s)<script id="__NEXT_DATA__" type="application/json">(.*?)</script>`)

// ExtractNextData pulls the __NEXT_DATA__ JSON payload out of a page.
func ExtractNextData(html []byte) ([]byte, bool) {
	m := nextDataRe.FindSubmatch(html)
	if m == nil {
		return nil, false
	}
	return m[1], true
}
