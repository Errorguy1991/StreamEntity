package streamengine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type TrendingItem struct {
	Rank        int     `json:"rank"`
	Title       string  `json:"title"`
	Year        string  `json:"year"`
	Type        string  `json:"type"`
	PosterURL   string  `json:"posterUrl"`
	ReleaseDate string  `json:"releaseDate"`
	Rating      float64 `json:"rating"`
	Overview    string  `json:"overview"`
}

type TrendingPayload struct {
	UpdatedAt   int64          `json:"updatedAt"`
	TmdbEnabled bool           `json:"tmdbEnabled"`
	Movies      []TrendingItem `json:"movies"`
	Series      []TrendingItem `json:"series"`
}

var (
	trendingMu     sync.Mutex
	trendingCache  *TrendingPayload
	trendingLastMs int64
	tmdbKeyMu      sync.RWMutex
	tmdbKeyValue   string
	tmdbKeyFile    string
	trendingTTLMs  = int64(15 * 60 * 1000)

	reYear = regexp.MustCompile(`(19\d{2}|20\d{2})`)
)

func initTmdbKeyStorage(dataDir string) {
	if dataDir == "" {
		return
	}
	tmdbKeyMu.Lock()
	defer tmdbKeyMu.Unlock()
	tmdbKeyFile = filepath.Join(dataDir, "tmdb_key.txt")
	if b, err := os.ReadFile(tmdbKeyFile); err == nil {
		tmdbKeyValue = strings.TrimSpace(string(b))
	}
}

func getTmdbKey() string {
	tmdbKeyMu.RLock()
	defer tmdbKeyMu.RUnlock()
	return tmdbKeyValue
}

func setTmdbKey(k string) {
	k = strings.TrimSpace(k)
	tmdbKeyMu.Lock()
	tmdbKeyValue = k
	f := tmdbKeyFile
	tmdbKeyMu.Unlock()
	if f != "" {
		_ = os.WriteFile(f, []byte(k), 0o600)
	}
	trendingMu.Lock()
	trendingCache = nil
	trendingLastMs = 0
	trendingMu.Unlock()
}

func getTrending(force bool, limit int) TrendingPayload {
	if limit <= 0 {
		limit = 10
	}
	if limit > 30 {
		limit = 30
	}
	nowMs := time.Now().UnixMilli()
	trendingMu.Lock()
	if !force && trendingCache != nil && (nowMs-trendingLastMs) < trendingTTLMs {
		cp := slicePayload(*trendingCache, limit)
		trendingMu.Unlock()
		return cp
	}
	trendingMu.Unlock()

	tmdbKey := getTmdbKey()
	var movies []TrendingItem
	var series []TrendingItem
	usedTmdb := false

	// 1. Primary: Official TMDB Weekly Trending API (supports both v3 api_key and v4 Bearer token)
	if tmdbKey != "" {
		movies = fetchTmdbTrending("movie", tmdbKey, 30)
		series = fetchTmdbTrending("tv", tmdbKey, 30)
		usedTmdb = len(movies) > 0 || len(series) > 0
	}

	// 2. Instant zero-key fallback: Cinemeta Top Trending catalog (posters, IMDb ratings, dates, synopses)
	if len(movies) == 0 {
		movies = fetchCinemetaCatalog("movie", 30)
	}
	if len(series) == 0 {
		series = fetchCinemetaCatalog("series", 30)
	}

	if movies == nil {
		movies = []TrendingItem{}
	}
	if series == nil {
		series = []TrendingItem{}
	}

	payload := TrendingPayload{
		UpdatedAt:   time.Now().UnixMilli(),
		TmdbEnabled: usedTmdb,
		Movies:      movies,
		Series:      series,
	}

	if len(movies) > 0 || len(series) > 0 {
		trendingMu.Lock()
		cp := payload
		trendingCache = &cp
		trendingLastMs = time.Now().UnixMilli()
		trendingMu.Unlock()
	}

	return slicePayload(payload, limit)
}

func slicePayload(p TrendingPayload, limit int) TrendingPayload {
	out := p
	if len(out.Movies) > limit {
		out.Movies = out.Movies[:limit]
	}
	if len(out.Series) > limit {
		out.Series = out.Series[:limit]
	}
	return out
}

func fetchTmdbTrending(mediaType, key string, maxItems int) []TrendingItem {
	var out []TrendingItem
	isBearer := strings.HasPrefix(key, "eyJ")
	itemType := "movie"
	if mediaType == "tv" {
		itemType = "series"
	}

	for page := 1; page <= 2 && len(out) < maxItems; page++ {
		var u string
		var bearer string
		if isBearer {
			u = "https://api.themoviedb.org/3/trending/" + mediaType + "/week?language=en-US&page=" + strconv.Itoa(page)
			bearer = key
		} else {
			u = "https://api.themoviedb.org/3/trending/" + mediaType + "/week?language=en-US&page=" + strconv.Itoa(page) + "&api_key=" + url.QueryEscape(key)
		}
		body := httpGetJSON(u, bearer)
		if body == "" {
			continue
		}
		var parsed struct {
			Results []struct {
				Title        string  `json:"title"`
				Name         string  `json:"name"`
				ReleaseDate  string  `json:"release_date"`
				FirstAirDate string  `json:"first_air_date"`
				PosterPath   string  `json:"poster_path"`
				VoteAverage  float64 `json:"vote_average"`
				Overview     string  `json:"overview"`
			} `json:"results"`
		}
		if err := json.Unmarshal([]byte(body), &parsed); err != nil {
			continue
		}
		for _, r := range parsed.Results {
			if len(out) >= maxItems {
				break
			}
			title := strings.TrimSpace(r.Title)
			relDate := strings.TrimSpace(r.ReleaseDate)
			if mediaType == "tv" {
				title = strings.TrimSpace(r.Name)
				relDate = strings.TrimSpace(r.FirstAirDate)
			}
			if title == "" {
				continue
			}
			year := ""
			if len(relDate) >= 4 {
				year = relDate[:4]
			}
			posterURL := ""
			if strings.TrimSpace(r.PosterPath) != "" {
				posterURL = "https://image.tmdb.org/t/p/w500" + strings.TrimSpace(r.PosterPath)
			}
			out = append(out, TrendingItem{
				Rank:        len(out) + 1,
				Title:       title,
				Year:        year,
				Type:        itemType,
				PosterURL:   posterURL,
				ReleaseDate: relDate,
				Rating:      r.VoteAverage,
				Overview:    strings.TrimSpace(r.Overview),
			})
		}
	}
	return out
}

func fetchCinemetaCatalog(mediaType string, maxItems int) []TrendingItem {
	var out []TrendingItem
	u := "https://v3-cinemeta.strem.io/catalog/" + mediaType + "/top.json"
	body := httpGetJSON(u, "")
	if body == "" {
		return out
	}
	var parsed struct {
		Metas []struct {
			Name        string `json:"name"`
			ReleaseInfo string `json:"releaseInfo"`
			Released    string `json:"released"`
			Poster      string `json:"poster"`
			ImdbRating  string `json:"imdbRating"`
			Description string `json:"description"`
		} `json:"metas"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		return out
	}
	itemType := "movie"
	if mediaType == "series" {
		itemType = "series"
	}
	for _, m := range parsed.Metas {
		if len(out) >= maxItems {
			break
		}
		title := strings.TrimSpace(m.Name)
		if title == "" {
			continue
		}
		relDate := strings.TrimSpace(m.ReleaseInfo)
		if len(m.Released) >= 10 {
			relDate = m.Released[:10]
		}
		year := ""
		if match := reYear.FindString(m.ReleaseInfo + " " + m.Released); match != "" {
			year = match
		}
		rating, _ := strconv.ParseFloat(strings.TrimSpace(m.ImdbRating), 64)
		out = append(out, TrendingItem{
			Rank:        len(out) + 1,
			Title:       title,
			Year:        year,
			Type:        itemType,
			PosterURL:   strings.TrimSpace(m.Poster),
			ReleaseDate: relDate,
			Rating:      rating,
			Overview:    strings.TrimSpace(m.Description),
		})
	}
	return out
}

func httpGetJSON(urlStr, bearerToken string) string {
	client := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequest("GET", urlStr, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "StreamEntity-iOS/6.0")
	req.Header.Set("Accept", "application/json")
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}
	return string(b)
}
