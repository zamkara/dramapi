package dbx

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

// DramaItem is a drama from dramabox.com's server-rendered payloads.
type DramaItem struct {
	BookID          string   `json:"bookId"`
	OriginalBookID  string   `json:"originalBookId"`
	BookName        string   `json:"bookName"`
	Cover           string   `json:"cover"`
	CoverWap        string   `json:"coverWap,omitempty"`
	Introduction    string   `json:"introduction"`
	ChapterCount    int      `json:"chapterCount"`
	ViewCount       int      `json:"viewCount"`
	FollowCount     int      `json:"followCount"`
	Ratings         float64  `json:"ratings"`
	Tags            []string `json:"tags"`
	Labels          []string `json:"labels"`
	TypeOneName     string   `json:"typeOneName"`
	TypeTwoName     string   `json:"typeTwoName"`
	Author          string   `json:"author"`
	ReplacedBookName string  `json:"replacedBookName"`
	Language        string   `json:"language"`
}

// Chapter is a single episode.
type Chapter struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Index    int    `json:"index"`
	IndexStr string `json:"indexStr"`
	Unlock   bool   `json:"unlock"`
	MP4      string `json:"mp4"`
}

type TypeItem struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	ReplaceName string `json:"replaceName"`
	Checked     bool   `json:"checked"`
}

type SmallSection struct {
	Name  string      `json:"name"`
	Style string      `json:"style"`
	Items []DramaItem `json:"items"`
}

type nextData struct {
	Props struct {
		PageProps struct {
			BigList     []DramaItem   `json:"bigList"`
			SmallData   []SmallSection `json:"smallData"`
			BookList    []DramaItem   `json:"bookList"`
			BookInfo    *DramaItem    `json:"bookInfo"`
			ChapterList []Chapter     `json:"chapterList"`
			Recommends  []DramaItem   `json:"recommends"`
			Types       []TypeItem    `json:"types"`
			PageNo      int           `json:"pageNo"`
			Pages       int           `json:"pages"`
		} `json:"pageProps"`
	} `json:"props"`
}

func (c *Client) getJSON(url string, ttl time.Duration, out any) error {
	body, err := c.Get(url, ttl)
	if err != nil {
		return err
	}
	nd, ok := ExtractNextData(body)
	if !ok {
		return fmt.Errorf("dbx: __NEXT_DATA__ not found on %s", url)
	}
	return json.Unmarshal(nd, out)
}

// HomePage returns the homepage sections.
func (c *Client) HomePage() (sections []SmallSection, hero []DramaItem, err error) {
	var nd nextData
	if err = c.getJSON(BaseURL+"/", 10*time.Minute, &nd); err != nil {
		return nil, nil, err
	}
	return nd.Props.PageProps.SmallData, nd.Props.PageProps.BigList, nil
}

// Browse fetches a browse page (typeId + page). Returns items, total pages.
func (c *Client) Browse(typeID int, page int) (items []DramaItem, pages int, err error) {
	url := fmt.Sprintf("%s/browse/%d", BaseURL, typeID)
	if page > 1 {
		url = fmt.Sprintf("%s/%d", url, page)
	}
	var nd nextData
	if err = c.getJSON(url, 10*time.Minute, &nd); err != nil {
		return nil, 0, err
	}
	return nd.Props.PageProps.BookList, nd.Props.PageProps.Pages, nil
}

// Detail fetches a drama's detail page, following the slug redirect.
// Returns book info and the full episode list.
func (c *Client) Detail(bookID string) (*DramaItem, []Chapter, error) {
	url := fmt.Sprintf("%s/drama/%s", BaseURL, bookID)
	var nd nextData
	if err := c.getJSON(url, 6*time.Hour, &nd); err != nil {
		return nil, nil, err
	}
	pp := nd.Props.PageProps
	if pp.BookInfo == nil {
		return nil, nil, fmt.Errorf("dbx: no bookInfo for %s", bookID)
	}
	return pp.BookInfo, pp.ChapterList, nil
}

// Enrich ensures a DramaItem carries a coverWap alias and string bookId.
func Enrich(d *DramaItem) {
	if d.CoverWap == "" {
		d.CoverWap = d.Cover
	}
	if d.BookID == "" && d.OriginalBookID != "" {
		d.BookID = d.OriginalBookID
	}
}

// EpisodeDTO is the shape returned for /allepisode and embedded in /detail.
type EpisodeDTO struct {
	ChapterID   string `json:"chapterId"`
	RawChapterID string `json:"rawChapterId,omitempty"`
	ChapterName string `json:"chapterName"`
	Index       int    `json:"index"`
	IsCharge    int    `json:"isCharge,omitempty"`
	VideoPath   string `json:"videoPath"`
}

// ToEpisodes maps scraped chapters to the app-compatible episode shape.
func ToEpisodes(chapters []Chapter) []EpisodeDTO {
	out := make([]EpisodeDTO, 0, len(chapters))
	for _, ch := range chapters {
		isCharge := 0
		if !ch.Unlock {
			isCharge = 1
		}
		out = append(out, EpisodeDTO{
			ChapterID:    ch.ID,
			RawChapterID: ch.ID,
			ChapterName:  episodeName(ch),
			Index:        ch.Index,
			IsCharge:     isCharge,
			VideoPath:    ch.MP4,
		})
	}
	return out
}

func episodeName(ch Chapter) string {
	if ch.Name != "" {
		return ch.Name
	}
	if ch.IndexStr != "" {
		return "Episode " + ch.IndexStr
	}
	return "Episode " + strconv.Itoa(ch.Index+1)
}

// Book is a catalog entry for local search.
type Book struct {
	BookID          string   `json:"bookId"`
	BookName        string   `json:"bookName"`
	Cover           string   `json:"cover"`
	Introduction    string   `json:"introduction"`
	ChapterCount    int      `json:"chapterCount"`
	Tags            []string `json:"tags"`
	ReplacedBookName string  `json:"replacedBookName"`
}

// ToBook converts a DramaItem into a catalog entry.
func ToBook(d *DramaItem) Book {
	return Book{
		BookID:           d.BookID,
		BookName:         d.BookName,
		Cover:            d.Cover,
		Introduction:     d.Introduction,
		ChapterCount:     d.ChapterCount,
		Tags:             d.Tags,
		ReplacedBookName: d.ReplacedBookName,
	}
}
