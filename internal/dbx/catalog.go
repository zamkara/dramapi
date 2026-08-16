package dbx

import (
	"sort"
	"strings"
	"sync"
)

// Catalog is an in-memory searchable index of scraped books.
type Catalog struct {
	mu    sync.RWMutex
	books map[string]Book
	seen  map[string]bool // set of crawled page URLs
}

func NewCatalog() *Catalog {
	return &Catalog{
		books: make(map[string]Book),
		seen:  make(map[string]bool),
	}
}

func (cat *Catalog) Add(books []Book) {
	cat.mu.Lock()
	defer cat.mu.Unlock()
	for _, b := range books {
		if b.BookID != "" && b.BookName != "" {
			cat.books[b.BookID] = b
		}
	}
}

func (cat *Catalog) Size() int {
	cat.mu.RLock()
	defer cat.mu.RUnlock()
	return len(cat.books)
}

func (cat *Catalog) markSeen(url string) bool {
	cat.mu.Lock()
	defer cat.mu.Unlock()
	if cat.seen[url] {
		return false
	}
	cat.seen[url] = true
	return true
}

// Search returns books matching the query, best matches first.
func (cat *Catalog) Search(query string, limit int) []Book {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}

	cat.mu.RLock()
	books := make([]Book, 0, len(cat.books))
	for _, b := range cat.books {
		books = append(books, b)
	}
	cat.mu.RUnlock()

	type scored struct {
		book  Book
		score int
	}
	var hits []scored
	for _, b := range books {
		title := strings.ToLower(b.BookName)
		score := 0
		if strings.HasPrefix(title, q) {
			score = 100
		} else if strings.Contains(title, q) {
			score = 60
		} else if strings.Contains(strings.ToLower(b.Introduction), q) {
			score = 30
		} else {
			for _, t := range b.Tags {
				if strings.Contains(strings.ToLower(t), q) {
					score = 20
					break
				}
			}
		}
		if score > 0 {
			// title-length tiebreaker: shorter titles first
			hits = append(hits, scored{b, score - len(title)})
		}
	}

	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]Book, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.book)
	}
	return out
}
