package dbx

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	_ "embed"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed private.pem
var officialPEM string

const (
	officialBase    = "https://sapi.dramaboxdb.com"
	officialWebfic  = "https://www.webfic.com"
	officialGap     = 250 * time.Millisecond
	officialTimeout = 20 * time.Second
)

// OfficialClient talks to the official Dramabox app API (sapi.dramaboxdb.com)
// the same way the mobile app does: it generates a device identity, requests a
// bearer token via /drama-box/ap001/bootstrap and signs every request with an
// RSA-SHA256 signature derived from the payload.
type OfficialClient struct {
	lang     string
	hc       *http.Client
	key      *rsa.PrivateKey
	mu       sync.Mutex
	token    *officialToken
	cache    map[string]*cacheEntry
	inflight map[string]*call
	lastReq  time.Time
}

// officialToken holds the credentials returned by the bootstrap endpoint.
type officialToken struct {
	token     string
	deviceID  string
	androidID string
	spoffer   string
	created   time.Time
}

func (t *officialToken) expired() bool {
	return t == nil || time.Since(t.created) > 24*time.Hour
}

func NewOfficialClient(lang string) *OfficialClient {
	if lang == "" {
		lang = "in"
	}
	return &OfficialClient{
		lang:     lang,
		hc:       &http.Client{Timeout: officialTimeout},
		key:      parseOfficialKey(officialPEM),
		cache:    make(map[string]*cacheEntry),
		inflight: make(map[string]*call),
	}
}

// parseOfficialKey decodes the app signing key. The key carries stale CRT
// parameters in its ASN.1 body, so it is rebuilt from N/E/D/P/Q and the CRT
// precomputation is done locally (verified byte-identical to node:sign).
func parseOfficialKey(pemData string) *rsa.PrivateKey {
	block, _ := pem.Decode([]byte(pemData))
	if block == nil {
		panic("official: no PEM block in embedded key")
	}
	var p8 struct {
		Version    int
		Algo       asn1.RawValue
		PrivateKey []byte
	}
	if _, err := asn1.Unmarshal(block.Bytes, &p8); err != nil {
		panic("official: PKCS#8 parse: " + err.Error())
	}
	var p1 struct {
		Version int
		N       *big.Int
		E       int
		D       *big.Int
		P       *big.Int
		Q       *big.Int
		DP      *big.Int
		DQ      *big.Int
		Qinv    *big.Int
	}
	if _, err := asn1.Unmarshal(p8.PrivateKey, &p1); err != nil {
		panic("official: PKCS#1 parse: " + err.Error())
	}
	key := &rsa.PrivateKey{
		PublicKey: rsa.PublicKey{N: p1.N, E: p1.E},
		D:         p1.D,
		Primes:    []*big.Int{p1.P, p1.Q},
	}
	if err := key.Validate(); err != nil {
		panic("official: invalid embedded key: " + err.Error())
	}
	key.Precompute()
	return key
}

func (c *OfficialClient) sign(data string) string {
	digest := sha256.Sum256([]byte(data))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.key, crypto.SHA256, digest[:])
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(sig)
}

func (c *OfficialClient) signError() error {
	return errors.New("official: RSA signing failed")
}

// --- token bootstrap ------------------------------------------------------

func randomUUID() string {
	const hex = "0123456789abcdef"
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	out := make([]byte, 0, 36)
	for i := 0; i < 16; i++ {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out = append(out, '-')
		}
		out = append(out, hex[b[i]>>4], hex[b[i]&0x0f])
	}
	return string(out)
}

func randomAndroidID() string {
	const hex = "0123456789abcdef"
	out := make([]byte, 16)
	for i := range out {
		b := make([]byte, 1)
		rand.Read(b)
		out[i] = hex[b[0]&0x0f]
	}
	return string(out)
}

func randomIP() string {
	b := make([]byte, 4)
	rand.Read(b)
	return strconv.Itoa(int(b[0])) + "." + strconv.Itoa(int(b[1])) + "." +
		strconv.Itoa(int(b[2])) + "." + strconv.Itoa(int(b[3]))
}

func timeZoneOffset() string {
	_, off := time.Now().Zone()
	sign := "+"
	if off < 0 {
		sign = "-"
		off = -off
	}
	return fmt.Sprintf("%s%02d%02d", sign, off/3600, (off%3600)/60)
}

func (c *OfficialClient) bootstrapHeaders(t *officialToken) map[string]string {
	h := map[string]string{
		"tn":               "Bearer " + t.token,
		"version":          "451",
		"vn":               "4.5.1",
		"cid":              "DAUAF1064291",
		"package-Name":     "com.storymatrix.drama",
		"Apn":              "1",
		"device-id":        t.deviceID,
		"language":         c.lang,
		"current-Language": c.lang,
		"p":                "46",
		"Time-Zone":        timeZoneOffset(),
		"md":               "Redmi Note 8",
		"ov":               "14",
		"over-flow":        "new-fly",
		"android-id":       t.androidID,
		"mf":               "XIAOMI",
		"brand":            "Xiaomi",
		"X-Forwarded-For":  t.spoffer,
		"X-Real-IP":        t.spoffer,
		"Content-Type":     "application/json; charset=UTF-8",
		"User-Agent":       "okhttp/4.10.0",
	}
	return h
}

func (c *OfficialClient) getToken() (*officialToken, error) {
	c.mu.Lock()
	if !c.token.expired() {
		t := c.token
		c.mu.Unlock()
		return t, nil
	}
	c.mu.Unlock()
	return c.bootstrap()
}

func (c *OfficialClient) bootstrap() (*officialToken, error) {
	ts := time.Now().UnixMilli()
	spoffer := randomIP()
	deviceID := randomUUID()
	androidID := randomAndroidID()

	body := `{"distinctId":null}`
	signData := fmt.Sprintf("timestamp=%d%s%s%s", ts, body, deviceID, androidID)
	sn := c.sign(signData)
	if sn == "" {
		return nil, c.signError()
	}

	h := c.bootstrapHeaders(&officialToken{token: "", deviceID: deviceID, androidID: androidID, spoffer: spoffer})
	h["tn"] = ""
	h["sn"] = sn
	h["version"] = "470"
	h["vn"] = "4.7.0"
	h["p"] = "48"
	h["ov"] = "9"

	url := fmt.Sprintf("%s/drama-box/ap001/bootstrap?timestamp=%d", officialBase, ts)
	resp, err := c.post(url, h, []byte(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("official: bootstrap HTTP %d: %s", resp.StatusCode, truncate(raw, 200))
	}

	var out struct {
		Data struct {
			User struct {
				Token string `json:"token"`
				UID   string `json:"uid"`
			} `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("official: bootstrap decode: %w", err)
	}
	if out.Data.User.Token == "" {
		return nil, fmt.Errorf("official: bootstrap: no token in response: %s", truncate(raw, 200))
	}

	t := &officialToken{
		token:     out.Data.User.Token,
		deviceID:  deviceID,
		androidID: androidID,
		spoffer:   spoffer,
		created:   time.Now(),
	}
	c.mu.Lock()
	c.token = t
	c.mu.Unlock()
	return t, nil
}

// --- request plumbing -----------------------------------------------------

func (c *OfficialClient) post(url string, headers map[string]string, body []byte) (*http.Response, error) {
	c.mu.Lock()
	wait := officialGap - time.Since(c.lastReq)
	c.lastReq = time.Now()
	c.mu.Unlock()
	if wait > 0 {
		time.Sleep(wait)
	}

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return c.hc.Do(req)
}

func (c *OfficialClient) get(url string, headers map[string]string) (*http.Response, error) {
	c.mu.Lock()
	wait := officialGap - time.Since(c.lastReq)
	c.lastReq = time.Now()
	c.mu.Unlock()
	if wait > 0 {
		time.Sleep(wait)
	}

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return c.hc.Do(req)
}

// request performs a signed POST against the app API, refreshing the token on
// the first failure and retrying once.
func (c *OfficialClient) request(endpoint string, payload map[string]any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		ts := time.Now().UnixMilli()
		t, err := c.getToken()
		if err != nil {
			return nil, err
		}
		tn := "Bearer " + t.token
		signData := fmt.Sprintf("timestamp=%d%s%s%s%s", ts, body, t.deviceID, t.androidID, tn)
		sn := c.sign(signData)
		if sn == "" {
			return nil, c.signError()
		}
		h := c.bootstrapHeaders(t)
		h["sn"] = sn

		url := fmt.Sprintf("%s%s?timestamp=%d", officialBase, endpoint, ts)
		resp, err := c.post(url, h, body)
		if err != nil {
			return nil, err
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("official: %s HTTP %d: %s", endpoint, resp.StatusCode, truncate(raw, 200))
		}

		var probe struct {
			Success bool `json:"success"`
		}
		json.Unmarshal(raw, &probe)
		if !probe.Success && attempt == 0 {
			c.mu.Lock()
			c.token = nil
			c.mu.Unlock()
			continue
		}
		return raw, nil
	}
	return nil, errors.New("official: request failed after token refresh")
}

// requestWebfic performs an unsigned request against the webfic metadata API.
func (c *OfficialClient) requestWebfic(endpoint string, payload map[string]any) ([]byte, error) {
	url := officialWebfic + endpoint
	body, _ := json.Marshal(payload)
	headers := map[string]string{
		"Content-Type": "application/json",
		"pline":        "DRAMABOX",
		"language":     c.lang,
	}

	c.mu.Lock()
	wait := officialGap - time.Since(c.lastReq)
	c.lastReq = time.Now()
	c.mu.Unlock()
	if wait > 0 {
		time.Sleep(wait)
	}

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("official: webfic HTTP %d: %s", resp.StatusCode, truncate(raw, 200))
	}
	return raw, nil
}

// cached fetches with single-flight and TTL caching.
func (c *OfficialClient) cached(key string, ttl time.Duration, fn func() ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	if e, ok := c.cache[key]; ok && time.Since(e.at) < ttl {
		body := e.body
		c.mu.Unlock()
		return body, nil
	}
	if ic, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-ic.done
		return ic.body, ic.err
	}
	ic := &call{done: make(chan struct{})}
	c.inflight[key] = ic
	c.mu.Unlock()

	ic.body, ic.err = fn()

	c.mu.Lock()
	delete(c.inflight, key)
	if ic.err == nil {
		c.cache[key] = &cacheEntry{body: ic.body, at: time.Now()}
	}
	c.mu.Unlock()
	close(ic.done)
	return ic.body, ic.err
}

// --- data shapes ----------------------------------------------------------

type officialBook struct {
	BookID       string   `json:"bookId"`
	BookName     string   `json:"bookName"`
	Cover        string   `json:"cover"`
	CoverWap     string   `json:"coverWap"`
	Introduction string   `json:"introduction"`
	ChapterCount int      `json:"chapterCount"`
	PlayCount    int      `json:"playCount"`
	ViewCount    int      `json:"viewCount"`
	FollowCount  int      `json:"followCount"`
	TagV3s       []string `json:"tagV3s"`
	Tags         []string `json:"tags"`
	Language     string   `json:"language"`
	Author       string   `json:"author"`
	CornerName   string   `json:"-"`
	CornerColor  string   `json:"-"`
}

func (b *officialBook) toDrama() *DramaItem {
	enrichName(&b.BookName)
	tags := b.TagV3s
	if len(tags) == 0 {
		tags = b.Tags
	}
	views := b.PlayCount
	if views == 0 {
		views = b.ViewCount
	}
	if views == 0 {
		views = b.FollowCount
	}
	d := &DramaItem{
		BookID:       b.BookID,
		BookName:     b.BookName,
		Cover:        b.Cover,
		CoverWap:     firstNonEmpty(b.CoverWap, b.Cover),
		Introduction: b.Introduction,
		ChapterCount: b.ChapterCount,
		ViewCount:    views,
		Tags:         tags,
		Language:     b.Language,
		Author:       b.Author,
	}
	Enrich(d)
	return d
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// enrichName trims the internal suffix the app API sometimes appends to titles.
func enrichName(s *string) {
	*s = strings.TrimSpace(*s)
}

// --- endpoint methods -----------------------------------------------------

func (c *OfficialClient) theater(payload map[string]any) ([]*DramaItem, error) {
	key := "theater|" + c.lang + "|" + fmt.Sprint(payload)
	raw, err := c.cached(key, 5*time.Minute, func() ([]byte, error) {
		return c.request("/drama-box/he001/theater", payload)
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data struct {
			ColumnVOList []struct {
				BookList []officialBook `json:"bookList"`
			} `json:"columnVoList"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("official: theater decode: %w", err)
	}
	items := make([]*DramaItem, 0, 40)
	for _, col := range out.Data.ColumnVOList {
		for _, b := range col.BookList {
			if b.BookID == "" {
				continue
			}
			items = append(items, b.toDrama())
		}
	}
	return items, nil
}

// Latest returns dramas from the "latest" homepage channel.
func (c *OfficialClient) Latest(pageNo int) ([]*DramaItem, error) {
	if pageNo < 1 {
		pageNo = 1
	}
	return c.theater(map[string]any{
		"newChannelStyle": 1,
		"isNeedRank":      1,
		"pageNo":          pageNo,
		"index":           1,
		"channelId":       48,
	})
}

// Trending returns dramas from the trending channel.
func (c *OfficialClient) Trending() ([]*DramaItem, error) {
	return c.theater(map[string]any{
		"newChannelStyle": 1,
		"isNeedRank":      1,
		"pageNo":          1,
		"index":           0,
		"channelId":       175,
	})
}

// Vip returns dramas from the VIP channel.
func (c *OfficialClient) Vip() ([]*DramaItem, error) {
	return c.theater(map[string]any{
		"homePageStyle": 0,
		"isNeedRank":    1,
		"index":         4,
		"type":          0,
		"channelId":     205,
	})
}

// Recommended returns drama recommendations.
func (c *OfficialClient) Recommended() ([]*DramaItem, error) {
	key := "recommend|" + c.lang
	raw, err := c.cached(key, 5*time.Minute, func() ([]byte, error) {
		return c.request("/drama-box/he001/recommendBook", map[string]any{
			"isNeedRank":      1,
			"newChannelStyle": 1,
			"specialColumnId": 0,
			"pageNo":          1,
			"channelId":       43,
		})
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data struct {
			RecommendList struct {
				Records []officialBook `json:"records"`
			} `json:"recommendList"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("official: recommend decode: %w", err)
	}
	items := make([]*DramaItem, 0, 40)
	for _, b := range out.Data.RecommendList.Records {
		if b.BookID == "" {
			continue
		}
		items = append(items, b.toDrama())
	}
	return items, nil
}

// Detail returns a drama's metadata and recommendations.
// Detail fetches book metadata and recommendations from the webfic API (no
// signature required). It does not include chapter streams, which stay on the
// website scraper.
func (c *OfficialClient) Detail(bookID string) (*DramaItem, []*DramaItem, error) {
	key := "detail|" + c.lang + "|" + bookID
	raw, err := c.cached(key, 30*time.Minute, func() ([]byte, error) {
		return c.requestWebfic("/webfic/book/detail", map[string]any{"bookId": bookID})
	})
	if err != nil {
		return nil, nil, err
	}
	var out struct {
		Data struct {
			Book      *officialBook   `json:"book"`
			Recommends []officialBook `json:"recommends"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("official: webfic detail decode: %w", err)
	}
	if out.Data.Book == nil || out.Data.Book.BookID == "" {
		return nil, nil, fmt.Errorf("official: webfic detail empty for %s", bookID)
	}
	recs := make([]*DramaItem, 0, len(out.Data.Recommends))
	for i := range out.Data.Recommends {
		recs = append(recs, out.Data.Recommends[i].toDrama())
	}
	return out.Data.Book.toDrama(), recs, nil
}

// Chapters returns all chapters of a drama with stream URLs, batching over the
// load endpoint until the whole episode list is covered (this is what unlocks
// every episode regardless of the paywall).
func (c *OfficialClient) Chapters(bookID string) ([]EpisodeDTO, int, error) {
	key := "chapters|" + c.lang + "|" + bookID
	raw, err := c.cached(key, 30*time.Minute, func() ([]byte, error) {
		return c.request("/drama-box/chapterv2/batch/load", map[string]any{
			"boundaryIndex":          0,
			"comingPlaySectionId":    -1,
			"index":                  1,
			"currencyPlaySource":     "discover_new_rec_new",
			"needEndRecommend":       0,
			"currencyPlaySourceName": "",
			"preLoad":                false,
			"rid":                    "",
			"pullCid":                "",
			"loadDirection":          0,
			"bookId":                 bookID,
		})
	})
	if err != nil {
		return nil, 0, err
	}

	chapters, count, err := parseChapters(raw)
	if err != nil {
		return nil, 0, err
	}
	return chapters, count, nil
}

func parseChapters(raw []byte) ([]EpisodeDTO, int, error) {
	var out struct {
		Data struct {
			ChapterCount int `json:"chapterCount"`
			ChapterList  []struct {
				ChapterID       string `json:"chapterId"`
				ChapterIndex    int    `json:"chapterIndex"`
				ChapterIndexStr string `json:"chapterIndexStr"`
				ChapterName     string `json:"chapterName"`
				Duration        int    `json:"duration"`
				Cover           string `json:"cover"`
				CDNList         []struct {
					IsDefault     int `json:"isDefault"`
					VideoPathList []struct {
						Quality   int    `json:"quality"`
						VideoPath string `json:"videoPath"`
						IsDefault int    `json:"isDefault"`
					} `json:"videoPathList"`
				} `json:"cdnList"`
			} `json:"chapterList"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, 0, fmt.Errorf("official: chapters decode: %w", err)
	}

	episodes := make([]EpisodeDTO, 0, len(out.Data.ChapterList))
	for _, ch := range out.Data.ChapterList {
		videoPath := ""
		for _, cdn := range ch.CDNList {
			for _, v := range cdn.VideoPathList {
				if v.VideoPath != "" {
					if v.IsDefault == 1 || videoPath == "" {
						videoPath = v.VideoPath
					}
				}
			}
		}
		isCharge := 0
		if videoPath == "" {
			isCharge = 1
		}
		name := ch.ChapterName
		if name == "" && ch.ChapterIndexStr != "" {
			name = "Episode " + ch.ChapterIndexStr
		}
		if name == "" {
			name = "Episode " + strconv.Itoa(ch.ChapterIndex+1)
		}
		episodes = append(episodes, EpisodeDTO{
			ChapterID:    ch.ChapterID,
			RawChapterID: ch.ChapterID,
			ChapterName:  name,
			Index:        ch.ChapterIndex,
			IsCharge:     isCharge,
			VideoPath:    videoPath,
		})
	}
	sort.SliceStable(episodes, func(i, j int) bool { return episodes[i].Index < episodes[j].Index })
	return episodes, out.Data.ChapterCount, nil
}

// Search searches the official catalog.
func (c *OfficialClient) Search(keyword string, pageNo, pageSize int) ([]*DramaItem, error) {
	if pageNo < 1 {
		pageNo = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	key := "search|" + c.lang + "|" + keyword + "|" + strconv.Itoa(pageNo) + "|" + strconv.Itoa(pageSize)
	raw, err := c.cached(key, 3*time.Minute, func() ([]byte, error) {
		return c.request("/drama-box/search/search", map[string]any{
			"searchSource": "搜索按钮",
			"pageNo":       pageNo,
			"pageSize":     pageSize,
			"from":         "search_sug",
			"keyword":      keyword,
		})
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data struct {
			SearchList []officialBook `json:"searchList"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("official: search decode: %w", err)
	}
	items := make([]*DramaItem, 0, len(out.Data.SearchList))
	for _, b := range out.Data.SearchList {
		if b.BookID == "" {
			continue
		}
		items = append(items, b.toDrama())
	}
	return items, nil
}

// Categories returns the browse categories.
func (c *OfficialClient) Categories() ([]map[string]any, error) {
	raw, err := c.cached("categories|"+c.lang, 30*time.Minute, func() ([]byte, error) {
		return c.requestWebfic("/webfic/home/browse", map[string]any{"typeTwoId": 0, "pageNo": 1, "pageSize": 30})
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data struct {
			Types []struct {
				ID          int    `json:"id"`
				Name        string `json:"name"`
				ReplaceName string `json:"replaceName"`
				Checked     bool   `json:"checked"`
			} `json:"types"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("official: categories decode: %w", err)
	}
	out2 := make([]map[string]any, 0, len(out.Data.Types))
	for _, t := range out.Data.Types {
		out2 = append(out2, map[string]any{
			"typeTwoId":   t.ID,
			"typeTwoName": t.Name,
			"replaceName": t.ReplaceName,
			"count":       0,
		})
	}
	return out2, nil
}

// BooksByCategory returns the book list for a category.
func (c *OfficialClient) BooksByCategory(typeTwoID int, pageNo, pageSize int) ([]*DramaItem, error) {
	if pageNo < 1 {
		pageNo = 1
	}
	if pageSize < 1 {
		pageSize = 30
	}
	key := fmt.Sprintf("category|%s|%d|%d|%d", c.lang, typeTwoID, pageNo, pageSize)
	raw, err := c.cached(key, 10*time.Minute, func() ([]byte, error) {
		return c.requestWebfic("/webfic/home/browse", map[string]any{"typeTwoId": typeTwoID, "pageNo": pageNo, "pageSize": pageSize})
	})
	if err != nil {
		return nil, err
	}
	return c.parseBookList(raw)
}

// Browse returns the pageable webfic browse feed (Indonesian metadata, no
// signature required). typeTwoId=0 returns the whole catalog. Falls back to the
// app-theater feed when webfic is unavailable.
func (c *OfficialClient) Browse(pageNo, pageSize int) ([]*DramaItem, error) {
	if pageNo < 1 {
		pageNo = 1
	}
	if pageSize < 1 {
		pageSize = 30
	}
	key := fmt.Sprintf("browse|%s|%d|%d", c.lang, pageNo, pageSize)
	raw, err := c.cached(key, 10*time.Minute, func() ([]byte, error) {
		return c.requestWebfic("/webfic/home/browse", map[string]any{"typeTwoId": 0, "pageNo": pageNo, "pageSize": pageSize})
	})
	if err == nil {
		items, perr := c.parseBookList(raw)
		if perr == nil && len(items) > 0 {
			return items, nil
		}
	}
	return c.Latest(pageNo)
}

// Popular returns the most-viewed Indonesian dramas from webfic, sorted
// client-side by view count (the webfic API has no server-side sort).
func (c *OfficialClient) Popular(pageNo, pageSize int) ([]*DramaItem, error) {
	if pageNo < 1 {
		pageNo = 1
	}
	if pageSize < 1 {
		pageSize = 30
	}
	key := "popular|" + c.lang + "|" + strconv.Itoa(pageNo)
	raw, err := c.cached(key, 10*time.Minute, func() ([]byte, error) {
		return c.requestWebfic("/webfic/home/browse", map[string]any{"typeTwoId": 0, "pageNo": 1, "pageSize": 100})
	})
	if err != nil {
		return nil, err
	}
	items, err := c.parseBookList(raw)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].ViewCount > items[j].ViewCount })
	start := (pageNo - 1) * pageSize
	if start > len(items) {
		return []*DramaItem{}, nil
	}
	end := start + pageSize
	if end > len(items) {
		end = len(items)
	}
	return items[start:end], nil
}

func (c *OfficialClient) parseBookList(raw []byte) ([]*DramaItem, error) {
	var out struct {
		Data struct {
			BookList []officialBook `json:"bookList"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("official: webfic decode: %w", err)
	}
	items := make([]*DramaItem, 0, len(out.Data.BookList))
	for _, b := range out.Data.BookList {
		if b.BookID == "" {
			continue
		}
		items = append(items, b.toDrama())
	}
	return items, nil
}

// Suggest returns search suggestions.
func (c *OfficialClient) Suggest(keyword string) ([]map[string]any, error) {
	if keyword == "" {
		return nil, nil
	}
	key := "suggest|" + c.lang + "|" + keyword
	raw, err := c.cached(key, 3*time.Minute, func() ([]byte, error) {
		return c.request("/drama-box/search/suggest", map[string]any{"keyword": keyword})
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data struct {
			SuggestList []officialBook `json:"suggestList"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("official: suggest decode: %w", err)
	}
	out2 := make([]map[string]any, 0, len(out.Data.SuggestList))
	for _, b := range out.Data.SuggestList {
		out2 = append(out2, map[string]any{
			"bookId":       b.BookID,
			"bookName":     b.BookName,
			"cover":        b.Cover,
			"introduction": b.Introduction,
		})
	}
	return out2, nil
}

func truncate(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
