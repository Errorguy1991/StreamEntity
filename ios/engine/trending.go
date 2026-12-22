package streamengine

import (
	"encoding/json"
	"fmt"
	"html"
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

type parsedEntry struct {
	title         string
	year          string
	normalizedKey string
	mediaType     string
}

var (
	trendingMu     sync.Mutex
	trendingCache  *TrendingPayload
	trendingLastMs int64
	tmdbKeyMu      sync.RWMutex
	tmdbKeyValue   string
	tmdbKeyFile    string
	trendingTTLMs  = int64(15 * 60 * 1000)

	reDetailLink = regexp.MustCompile(`(?i)<a[^>]*href=["'][^"']*details\.php\?id=\d+[^"']*["'][^>]*>([^<]{4,220})</a>`)
	reTdLink     = regexp.MustCompile(`(?i)<td[^>]*>\s*<a[^>]*>([^<]{6,220})</a>`)
	reBracket    = regexp.MustCompile(`\[[^\]]*\]`)
	reBrace      = regexp.MustCompile(`\{[^}]*\}`)
	reSpaces     = regexp.MustCompile(`\s+`)
	reYear       = regexp.MustCompile(`\b(19\d{2}|20\d{2})\b`)
	reSeries     = regexp.MustCompile(`(?i)\b(S\d{1,2}(?:E\d{1,2})?|Season\s*\d+|Complete\s*Series|EP?\d{1,2})\b`)
	reCut        = regexp.MustCompile(`(?i)\b(S\d{1,2}(?:E\d{1,2})?(?:-E?\d{1,2})?|Season\s*\d+|Complete\s*Series|2160p|1080p|720p|480p|4K|UHD|HDR|HDR10\+?|DV|DoVi|WEB-?DL|WEBRip|BluRay|BDRip|BRRip|HDTS|HDCAM|CAM|TS|HDTV|DVDScr|x264|x265|H\.?264|H\.?265|HEVC|AV1|10bit|AAC|AC3|EAC3|DDP?5\.1|ATMOS|TrueHD|DTS|PROPER|REPACK|EXTENDED|UNRATED|DIRECTORS\s*CUT|CLEAN|NEW\s*SOURCE|MULTI|DUAL)\b`)
	reTrailPunct = regexp.MustCompile(`[()\-–—:]+$`)
	reNonAlnum   = regexp.MustCompile(`[^a-z0-9]+`)
	reSlugClean  = regexp.MustCompile(`[^a-z0-9 ]+`)
	reHTMLTags   = regexp.MustCompile(`<[^>]+>`)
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
	// Request highest-seeded (trending) first; fall back to plain category page if empty
	moviesHTML := httpGetText("https://uindex.org/search.php?c=1&sort=seeders&order=desc")
	if moviesHTML == "" || len(parseTitlesFromHTML(moviesHTML)) == 0 {
		moviesHTML = httpGetText("https://uindex.org/search.php?c=1")
	}
	tvHTML := httpGetText("https://uindex.org/search.php?c=2&sort=seeders&order=desc")
	if tvHTML == "" || len(parseTitlesFromHTML(tvHTML)) == 0 {
		tvHTML = httpGetText("https://uindex.org/search.php?c=2")
	}
	var homeHTML string
	if moviesHTML == "" || tvHTML == "" {
		homeHTML = httpGetText("https://uindex.org/")
	}

	var movieCands, seriesCands []parsedEntry
	if moviesHTML != "" {
		for _, raw := range parseTitlesFromHTML(moviesHTML) {
			if !isExcludedContent(raw) && !reSeries.MatchString(raw) {
				if p := parseCleanTitle(raw, "movie"); p != nil {
					movieCands = append(movieCands, *p)
				}
			}
		}
	}
	if tvHTML != "" {
		for _, raw := range parseTitlesFromHTML(tvHTML) {
			if !isExcludedContent(raw) {
				if p := parseCleanTitle(raw, "series"); p != nil {
					seriesCands = append(seriesCands, *p)
				}
			}
		}
	}
	if homeHTML != "" && (len(movieCands) == 0 || len(seriesCands) == 0) {
		for _, raw := range parseTitlesFromHTML(homeHTML) {
			if isExcludedContent(raw) {
				continue
			}
			if reSeries.MatchString(raw) {
				if p := parseCleanTitle(raw, "series"); p != nil {
					seriesCands = append(seriesCands, *p)
				}
			} else {
				if p := parseCleanTitle(raw, "movie"); p != nil {
					movieCands = append(movieCands, *p)
				}
			}
		}
	}

	dMovies := deduplicateEntries(movieCands)
	if len(dMovies) > 30 {
		dMovies = dMovies[:30]
	}
	dSeries := deduplicateEntries(seriesCands)
	if len(dSeries) > 30 {
		dSeries = dSeries[:30]
	}

	movies := make([]TrendingItem, 0, len(dMovies))
	for i, e := range dMovies {
		movies = append(movies, enrichTrendingItem(i+1, e, tmdbKey))
	}
	series := make([]TrendingItem, 0, len(dSeries))
	for i, e := range dSeries {
		series = append(series, enrichTrendingItem(i+1, e, tmdbKey))
	}

	payload := TrendingPayload{
		UpdatedAt:   time.Now().UnixMilli(),
		TmdbEnabled: tmdbKey != "",
		Movies:      movies,
		Series:      series,
	}

	if len(movies) > 0 || len(series) > 0 {
		trendingMu.Lock()
		trendingCache = &payload
		trendingLastMs = time.Now().UnixMilli()
		trendingMu.Unlock()
	}
	return slicePayload(payload, limit)
}

func slicePayload(p TrendingPayload, limit int) TrendingPayload {
	m := p.Movies
	if len(m) > limit {
		m = m[:limit]
	}
	s := p.Series
	if len(s) > limit {
		s = s[:limit]
	}
	return TrendingPayload{
		UpdatedAt:   p.UpdatedAt,
		TmdbEnabled: p.TmdbEnabled,
		Movies:      m,
		Series:      s,
	}
}

func parseTitlesFromHTML(body string) []string {
	var out []string
	for _, m := range reDetailLink.FindAllStringSubmatch(body, -1) {
		t := strings.TrimSpace(html.UnescapeString(m[1]))
		if t != "" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		for _, m := range reTdLink.FindAllStringSubmatch(body, -1) {
			t := strings.TrimSpace(html.UnescapeString(m[1]))
			if len(t) >= 6 && !strings.Contains(strings.ToLower(t), "http") {
				out = append(out, t)
			}
		}
	}
	return out
}

func isExcludedContent(raw string) bool {
	lower := strings.ToLower(raw)
	blocked := []string{
		"xxx", "porn", "adult", "erotic", "hentai", "nsfw", "18+", "onlyfans",
		"brazzers", "bangbros", "naughtyamerica", "playboy", "sex ",
		"repack", "fitgirl", "dodi", "codex", "skidrow", "plaza", "elamigos",
		"gog", "steamrip", "crack", "keygen", "patch", "iso", "ps4", "ps5",
		"nsw", "switch", "xbox", "pc game", "apk", "macos", "windows", "x64",
		"flac", "mp3", "320kbps", "discography", "album", "ost", "ebook", "epub", "pdf",
	}
	for _, b := range blocked {
		if strings.Contains(lower, b) {
			return true
		}
	}
	return false
}

func parseCleanTitle(raw, mediaType string) *parsedEntry {
	s := reBracket.ReplaceAllString(raw, " ")
	s = reBrace.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, ".", " ")
	s = strings.ReplaceAll(s, "_", " ")
	s = strings.TrimSpace(reSpaces.ReplaceAllString(s, " "))

	year := ""
	cutIdx := len(s)
	if ym := reYear.FindStringIndex(s); ym != nil {
		year = s[ym[0]:ym[1]]
		if ym[0] > 1 && ym[0] < cutIdx {
			cutIdx = ym[0]
		}
	}
	if tm := reCut.FindStringIndex(s); tm != nil {
		if tm[0] > 1 && tm[0] < cutIdx {
			cutIdx = tm[0]
		}
	}

	title := strings.TrimSpace(s[:cutIdx])
	title = reTrailPunct.ReplaceAllString(title, "")
	title = strings.TrimSpace(reSpaces.ReplaceAllString(title, " "))
	if len(title) < 2 || len(title) > 90 {
		return nil
	}
	norm := reNonAlnum.ReplaceAllString(strings.ToLower(title), "")
	if len(norm) < 2 {
		return nil
	}
	return &parsedEntry{
		title:         title,
		year:          year,
		normalizedKey: norm,
		mediaType:     mediaType,
	}
}

func deduplicateEntries(in []parsedEntry) []parsedEntry {
	idxMap := make(map[string]int, len(in))
	out := make([]parsedEntry, 0, len(in))
	for _, e := range in {
		if idx, exists := idxMap[e.normalizedKey]; exists {
			if out[idx].year == "" && e.year != "" {
				out[idx] = e
			}
		} else {
			idxMap[e.normalizedKey] = len(out)
			out = append(out, e)
		}
	}
	return out
}

func enrichTrendingItem(rank int, e parsedEntry, tmdbKey string) TrendingItem {
	if tmdbKey != "" {
		if it := fetchTmdbItem(e, tmdbKey); it != nil {
			it.Rank = rank
			return *it
		}
	}
	if e.mediaType == "series" {
		if it := fetchTvMazeItem(e); it != nil {
			it.Rank = rank
			if it.PosterURL == "" {
				if imdb := fetchImdbSuggestionItem(e); imdb != nil {
					it.PosterURL = imdb.PosterURL
					if it.ReleaseDate == "" {
						it.ReleaseDate = imdb.ReleaseDate
					}
				}
			}
			return *it
		}
		if imdb := fetchImdbSuggestionItem(e); imdb != nil {
			imdb.Rank = rank
			return *imdb
		}
	} else {
		imdb := fetchImdbSuggestionItem(e)
		itunes := fetchItunesItem(e)
		if imdb != nil {
			imdb.Rank = rank
			if imdb.PosterURL == "" && itunes != nil {
				imdb.PosterURL = itunes.PosterURL
			}
			if itunes != nil && len(itunes.ReleaseDate) >= 10 {
				imdb.ReleaseDate = itunes.ReleaseDate
			}
			if itunes != nil && itunes.Overview != "" {
				imdb.Overview = itunes.Overview
			}
			return *imdb
		}
		if itunes != nil {
			itunes.Rank = rank
			return *itunes
		}
	}
	return TrendingItem{
		Rank:        rank,
		Title:       e.title,
		Year:        e.year,
		Type:        e.mediaType,
		ReleaseDate: e.year,
	}
}

func fetchTmdbItem(e parsedEntry, apiKey string) *TrendingItem {
	endpoint := "movie"
	if e.mediaType == "series" {
		endpoint = "tv"
	}
	q := url.QueryEscape(e.title)
	yp := ""
	if e.year != "" {
		if e.mediaType == "series" {
			yp = "&first_air_date_year=" + e.year
		} else {
			yp = "&year=" + e.year
		}
	}
	body := httpGetText(fmt.Sprintf("https://api.themoviedb.org/3/search/%s?api_key=%s&query=%s%s&include_adult=false", endpoint, url.QueryEscape(apiKey), q, yp))
	if body == "" {
		return nil
	}
	var res struct {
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
	if err := json.Unmarshal([]byte(body), &res); err != nil || len(res.Results) == 0 {
		return nil
	}
	f := res.Results[0]
	title := f.Title
	rel := f.ReleaseDate
	if e.mediaType == "series" {
		title = f.Name
		rel = f.FirstAirDate
	}
	if title == "" {
		title = e.title
	}
	yr := e.year
	if len(rel) >= 4 {
		yr = rel[:4]
	}
	poster := ""
	if f.PosterPath != "" {
		poster = "https://image.tmdb.org/t/p/w500" + f.PosterPath
	}
	return &TrendingItem{
		Title:       title,
		Year:        yr,
		Type:        e.mediaType,
		PosterURL:   poster,
		ReleaseDate: rel,
		Rating:      f.VoteAverage,
		Overview:    f.Overview,
	}
}

func fetchImdbSuggestionItem(e parsedEntry) *TrendingItem {
	slug := strings.TrimSpace(reSlugClean.ReplaceAllString(strings.ToLower(e.title), ""))
	slug = reSpaces.ReplaceAllString(slug, "_")
	if slug == "" {
		return nil
	}
	firstChar := string(slug[0])
	body := httpGetText(fmt.Sprintf("https://v3.sg.media-imdb.com/suggestion/%s/%s.json", firstChar, url.QueryEscape(slug)))
	if body == "" {
		return nil
	}
	var res struct {
		D []struct {
			ID  string `json:"id"`
			L   string `json:"l"`
			QID string `json:"qid"`
			Y   int    `json:"y"`
			S   string `json:"s"`
			I   *struct {
				ImageURL string `json:"imageUrl"`
			} `json:"i"`
		} `json:"d"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil || len(res.D) == 0 {
		return nil
	}
	wantYear, _ := strconv.Atoi(e.year)
	bestIdx := -1
	for i, c := range res.D {
		isMatch := false
		if e.mediaType == "series" {
			isMatch = c.QID == "tvSeries" || c.QID == "tvMiniSeries" || c.QID == "tvSpecial"
		} else {
			isMatch = c.QID == "movie" || c.QID == "tvMovie" || c.QID == "video"
		}
		if !isMatch || c.I == nil || c.I.ImageURL == "" {
			continue
		}
		if wantYear > 0 && c.Y == wantYear {
			bestIdx = i
			break
		}
		if bestIdx == -1 {
			bestIdx = i
		}
	}
	if bestIdx == -1 {
		return nil
	}
	chosen := res.D[bestIdx]
	poster := strings.Replace(chosen.I.ImageURL, "._V1_.jpg", "._V1_SX600.jpg", 1)
	yr := e.year
	if chosen.Y > 0 {
		yr = strconv.Itoa(chosen.Y)
	}
	title := chosen.L
	if title == "" {
		title = e.title
	}
	ov := ""
	if chosen.S != "" {
		ov = "Starring: " + chosen.S
	}
	rating := 0.0
	rel := yr
	// Enrich with IMDb rating, release date, and synopsis via public Cinemeta API
	if strings.HasPrefix(chosen.ID, "tt") {
		cType := "movie"
		if e.mediaType == "series" {
			cType = "series"
		}
		if cBody := httpGetText(fmt.Sprintf("https://v3-cinemeta.strem.io/meta/%s/%s.json", cType, chosen.ID)); cBody != "" {
			var cRes struct {
				Meta struct {
					ImdbRating  string `json:"imdbRating"`
					Released    string `json:"released"`
					Description string `json:"description"`
				} `json:"meta"`
			}
			if err := json.Unmarshal([]byte(cBody), &cRes); err == nil {
				if rVal, err := strconv.ParseFloat(strings.TrimSpace(cRes.Meta.ImdbRating), 64); err == nil && rVal > 0 {
					rating = rVal
				}
				if len(cRes.Meta.Released) >= 10 {
					rel = cRes.Meta.Released[:10]
				}
				if strings.TrimSpace(cRes.Meta.Description) != "" {
					ov = strings.TrimSpace(cRes.Meta.Description)
				}
			}
		}
	}
	return &TrendingItem{
		Title:       title,
		Year:        yr,
		Type:        e.mediaType,
		PosterURL:   poster,
		ReleaseDate: rel,
		Rating:      rating,
		Overview:    ov,
	}
}

func fetchTvMazeItem(e parsedEntry) *TrendingItem {
	body := httpGetText("https://api.tvmaze.com/singlesearch/shows?q=" + url.QueryEscape(e.title))
	if body == "" {
		return nil
	}
	var res struct {
		Name      string `json:"name"`
		Premiered string `json:"premiered"`
		Summary   string `json:"summary"`
		Image     *struct {
			Original string `json:"original"`
			Medium   string `json:"medium"`
		} `json:"image"`
		Rating *struct {
			Average float64 `json:"average"`
		} `json:"rating"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		return nil
	}
	title := res.Name
	if title == "" {
		title = e.title
	}
	yr := e.year
	if len(res.Premiered) >= 4 {
		yr = res.Premiered[:4]
	}
	img := ""
	if res.Image != nil {
		if res.Image.Original != "" {
			img = res.Image.Original
		} else {
			img = res.Image.Medium
		}
	}
	rating := 0.0
	if res.Rating != nil {
		rating = res.Rating.Average
	}
	sum := strings.TrimSpace(reHTMLTags.ReplaceAllString(res.Summary, ""))
	return &TrendingItem{
		Title:       title,
		Year:        yr,
		Type:        "series",
		PosterURL:   img,
		ReleaseDate: res.Premiered,
		Rating:      rating,
		Overview:    sum,
	}
}

func fetchItunesItem(e parsedEntry) *TrendingItem {
	term := e.title
	if e.year != "" {
		term = e.title + " " + e.year
	}
	queryIt := func(t string) *TrendingItem {
		body := httpGetText("https://itunes.apple.com/search?media=movie&entity=movie&limit=1&term=" + url.QueryEscape(t))
		if body == "" {
			return nil
		}
		var res struct {
			Results []struct {
				TrackName        string `json:"trackName"`
				ReleaseDate      string `json:"releaseDate"`
				ArtworkUrl100    string `json:"artworkUrl100"`
				LongDescription  string `json:"longDescription"`
				ShortDescription string `json:"shortDescription"`
			} `json:"results"`
		}
		if err := json.Unmarshal([]byte(body), &res); err != nil || len(res.Results) == 0 {
			return nil
		}
		f := res.Results[0]
		rel := f.ReleaseDate
		if len(rel) >= 10 {
			rel = rel[:10]
		}
		yr := e.year
		if len(rel) >= 4 {
			yr = rel[:4]
		}
		art := strings.Replace(f.ArtworkUrl100, "100x100bb", "600x900bb", 1)
		desc := f.LongDescription
		if desc == "" {
			desc = f.ShortDescription
		}
		title := f.TrackName
		if title == "" {
			title = e.title
		}
		return &TrendingItem{
			Title:       title,
			Year:        yr,
			Type:        "movie",
			PosterURL:   art,
			ReleaseDate: rel,
			Overview:    desc,
		}
	}
	if it := queryIt(term); it != nil {
		return it
	}
	if e.year != "" {
		return queryIt(e.title)
	}
	return nil
}

func httpGetText(u string) string {
	client := &http.Client{Timeout: 7 * time.Second}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPad; StreamEntity)")
	req.Header.Set("Accept", "text/html,application/json;q=0.9,*/*;q=0.8")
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
