package dbx

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"
)

// Server is the dramabox scraping API server.
type Server struct {
	Client   *Client
	Official *OfficialClient
	Catalog  *Catalog
	addr     string
}

func NewServer(addr string) *Server {
	return &Server{
		Client:   NewClient(),
		Official: NewOfficialClient("in"),
		Catalog:  NewCatalog(),
		addr:     addr,
	}
}

// Run starts the HTTP server and the background catalog crawler.
func (s *Server) Run() error {
	go s.crawlCatalog()
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.route)
	log.Printf("dramabox API listening on %s", s.addr)
	return http.ListenAndServe(s.addr, withCORS(mux))
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	path := r.URL.Path
	switch {
	case path == "/healthz" || path == "/":
		writeJSON(w, http.StatusOK, map[string]any{
			"name":      "dramabox",
			"catalog":   s.Catalog.Size(),
			"status":    "ok",
			"time":      time.Now().UTC().Format(time.RFC3339),
		})
		return
	case path == "/api/dramabox/latest":
		s.handleList(w, "latest")
		return
	case path == "/api/dramabox/trending":
		s.handleList(w, "trending")
		return
	case path == "/api/dramabox/foryou":
		s.handleList(w, "foryou")
		return
	case path == "/api/dramabox/dubindo":
		s.handleOfficialList(w, r, "dubindo")
		return
	case path == "/api/dramabox/vip":
		s.handleOfficialList(w, r, "vip")
		return
	case path == "/api/dramabox/recommended":
		s.handleOfficialList(w, r, "recommended")
		return
	case path == "/api/dramabox/categories":
		s.handleCategories(w)
		return
	case path == "/api/dramabox/suggest":
		s.handleSuggest(w, r.URL.Query().Get("query"))
		return
	case path == "/api/dramabox/search":
		s.handleSearch(w, r)
		return
	case path == "/api/dramabox/detail":
		s.handleDetail(w, r.URL.Query().Get("bookId"))
		return
	case path == "/api/dramabox/allepisode":
		s.handleEpisodes(w, r.URL.Query().Get("bookId"))
		return
	}

	// Path-style variants: /api/dramabox/detail/{bookId} and /allepisode/{bookId}
	if m, ok := matchPath(path, "/api/dramabox/detail"); ok {
		s.handleDetail(w, m)
		return
	}
	if m, ok := matchPath(path, "/api/dramabox/allepisode"); ok {
		s.handleEpisodes(w, m)
		return
	}

	writeError(w, http.StatusNotFound, "not found: "+path)
}

func matchPath(path, prefix string) (string, bool) {
	if !hasPrefix(path, prefix+"/") {
		return "", false
	}
	return path[len(prefix)+1:], true
}

func hasPrefix(s, p string) bool {
	return len(s) >= len(p) && s[:len(p)] == p
}

// --- list assembly -------------------------------------------------------

func (s *Server) handleList(w http.ResponseWriter, kind string) {
	items, err := s.list(kind)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, items)
}

// handleOfficialList serves lists from the official app API (dubindo, vip,
// recommended) with a sansekai-compatible {data: [...]} envelope.
func (s *Server) handleOfficialList(w http.ResponseWriter, r *http.Request, kind string) {
	var items []*DramaItem
	var err error
	switch kind {
	case "dubindo":
		page := atoiDefault(r.URL.Query().Get("pageNo"), 1)
		if p := atoiDefault(r.URL.Query().Get("page"), 0); p > 0 {
			page = p
		}
		if page < 1 {
			page = 1
		}
		classify := r.URL.Query().Get("classify")
		if classify == "terpopuler" {
			items, err = s.Official.Popular(page, 30)
		} else {
			items, err = s.Official.Browse(page, 30)
		}
	case "vip":
		items, err = s.Official.Vip()
		if err != nil {
			items, err = s.Official.Popular(1, 30)
		}
	case "recommended":
		items, err = s.Official.Recommended()
		if err != nil {
			items, err = s.Official.Browse(2, 30)
		}
	default:
		writeError(w, http.StatusBadRequest, "unknown list kind")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "official failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": items})
}

func (s *Server) handleCategories(w http.ResponseWriter) {
	cats, err := s.Official.Categories()
	if err != nil {
		writeError(w, http.StatusBadGateway, "official failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": cats})
}

func (s *Server) handleSuggest(w http.ResponseWriter, q string) {
	if q == "" {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{}})
		return
	}
	results, err := s.Official.Suggest(q)
	if err != nil {
		books := s.Catalog.Search(q, 8)
		sugg := make([]map[string]any, 0, len(books))
		for _, b := range books {
			sugg = append(sugg, map[string]any{
				"bookId":   b.BookID,
				"bookName": b.BookName,
				"cover":    b.Cover,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": sugg})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": results})
}

func (s *Server) list(kind string) ([]DramaItem, error) {
	switch kind {
	case "trending":
		home, hero, err := s.Client.HomePage()
		if err != nil {
			return nil, err
		}
		var items []DramaItem
		items = append(items, hero...)
		for _, sec := range home {
			items = append(items, sec.Items...)
		}
		if b, _, err := s.Client.Browse(0, 1); err == nil {
			items = append(items, b...)
		}
		return dedupe(items)[:min(40, len(dedupe(items)))], nil

	case "foryou":
		var items []DramaItem
		for _, p := range []int{2, 3} {
			b, _, err := s.Client.Browse(0, p)
			if err != nil {
				return nil, err
			}
			items = append(items, b...)
		}
		return dedupe(items)[:min(40, len(dedupe(items)))], nil

	case "latest":
		var items []DramaItem
		for _, p := range []int{4, 5, 6} {
			b, _, err := s.Client.Browse(0, p)
			if err != nil {
				return nil, err
			}
			items = append(items, b...)
		}
		return dedupe(items)[:min(40, len(dedupe(items)))], nil
	}
	return nil, fmt.Errorf("unknown list kind %q", kind)
}

func dedupe(items []DramaItem) []DramaItem {
	seen := make(map[string]bool, len(items))
	out := make([]DramaItem, 0, len(items))
	for _, it := range items {
		if it.BookID == "" || seen[it.BookID] {
			continue
		}
		seen[it.BookID] = true
		Enrich(&it)
		out = append(out, it)
	}
	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// --- search --------------------------------------------------------------

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("query")
	if q == "" {
		q = r.URL.Query().Get("q")
	}
	if q == "" {
		writeJSON(w, http.StatusOK, []Book{})
		return
	}
	items, err := s.Official.Search(q, 1, 20)
	if err != nil {
		books := s.Catalog.Search(q, 80)
		items := make([]DramaItem, 0, len(books))
		for _, b := range books {
			items = append(items, DramaItem{
				BookID:       b.BookID,
				BookName:     b.BookName,
				Cover:        b.Cover,
				CoverWap:     b.Cover,
				Tags:         b.Tags,
				ChapterCount: b.ChapterCount,
			})
		}
		writeJSON(w, http.StatusOK, items)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

// --- detail & episodes ---------------------------------------------------

func (s *Server) handleDetail(w http.ResponseWriter, bookID string) {
	if bookID == "" {
		writeError(w, http.StatusBadRequest, "bookId required")
		return
	}
	detail, recs, err := s.Official.Detail(bookID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "official failed: "+err.Error())
		return
	}
	episodes, total, err := s.Official.Chapters(bookID)
	if err != nil {
		info, chapters, cerr := s.Client.Detail(bookID)
		if cerr != nil {
			writeError(w, http.StatusBadGateway, "episodes failed: "+err.Error()+"; "+cerr.Error())
			return
		}
		detail = mergeDetail(detail, info)
		episodes = ToEpisodes(chapters)
		total = len(episodes)
	}
	if total == 0 {
		total = detail.ChapterCount
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"bookId":          detail.BookID,
		"bookName":        detail.BookName,
		"cover":           detail.Cover,
		"coverWap":        detail.CoverWap,
		"introduction":    detail.Introduction,
		"tags":            detail.Tags,
		"labels":          detail.Labels,
		"viewCount":       detail.ViewCount,
		"followCount":     detail.FollowCount,
		"ratings":         detail.Ratings,
		"typeTwoName":     detail.TypeTwoName,
		"author":          detail.Author,
		"replacedBookName": detail.ReplacedBookName,
		"recommendList":   recs,
		"chapterList":     episodes,
		"chapterCount":    total,
	})
}

// mergeDetail overlays scraped book info onto webfic metadata (webfic wins for
// text, scraper for playCount). It never returns nil.
func mergeDetail(webfic *DramaItem, scraped *DramaItem) *DramaItem {
	base := webfic
	if base == nil {
		base = &DramaItem{}
	}
	if scraped != nil {
		if base.ViewCount == 0 {
			base.ViewCount = scraped.ViewCount
		}
		if base.ChapterCount == 0 {
			base.ChapterCount = scraped.ChapterCount
		}
	}
	return base
}

func (s *Server) handleEpisodes(w http.ResponseWriter, bookID string) {
	if bookID == "" {
		writeError(w, http.StatusBadRequest, "bookId required")
		return
	}
	episodes, total, err := s.Official.Chapters(bookID)
	if err != nil {
		_, chapters, cerr := s.Client.Detail(bookID)
		if cerr != nil {
			writeError(w, http.StatusBadGateway, "episodes failed: "+err.Error()+"; "+cerr.Error())
			return
		}
		var dtos []EpisodeDTO
		for _, ch := range chapters {
			isCharge := 0
			if !ch.Unlock {
				isCharge = 1
			}
			dtos = append(dtos, EpisodeDTO{
				ChapterID:    ch.ID,
				RawChapterID: ch.ID,
				ChapterName:  episodeName(ch),
				Index:        ch.Index,
				IsCharge:     isCharge,
				VideoPath:    ch.MP4,
			})
		}
		episodes = dtos
		total = len(dtos)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data":         episodes,
		"chapterCount": total,
	})
}

// --- catalog crawler -----------------------------------------------------

func (s *Server) crawlCatalog() {
	log.Printf("catalog crawler starting")
	// discover total pages from browse/0 page 1
	items, pages, err := s.Client.Browse(0, 1)
	if err != nil {
		log.Printf("crawler: initial browse failed: %v", err)
		return
	}
	books := make([]Book, 0, len(items))
	for _, it := range items {
		books = append(books, ToBook(&it))
	}
	s.Catalog.Add(books)
	log.Printf("crawler: page 1/%d (%d books)", pages, len(books))

	for p := 2; p <= pages; p++ {
		url := fmt.Sprintf("%s/browse/0/%d", BaseURL, p)
		if !s.Catalog.markSeen(url) {
			continue
		}
		items, _, err := s.Client.Browse(0, p)
		if err != nil {
			log.Printf("crawler: page %d failed: %v (pause)", p, err)
			time.Sleep(2 * time.Second)
			continue
		}
		books := make([]Book, 0, len(items))
		for _, it := range items {
			books = append(books, ToBook(&it))
		}
		s.Catalog.Add(books)
		if p%50 == 0 || p == pages {
			log.Printf("crawler: %d/%d pages, catalog size %d", p, pages, s.Catalog.Size())
		}
	}
	log.Printf("crawler: done, catalog size %d", s.Catalog.Size())
}

// --- helpers -------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func atoiDefault(s string, d int) int {
	if s == "" {
		return d
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return d
	}
	return n
}
