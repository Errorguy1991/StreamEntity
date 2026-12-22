package streamengine

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/storage"
	"github.com/gorilla/websocket"
	qrcode "github.com/skip2/go-qrcode"
)

type speedSample struct {
	lastRead    int64
	lastWritten int64
	lastTime    time.Time
	downSpeed   float64
	upSpeed     float64
}

type EngineState struct {
	mu       sync.Mutex
	client   *torrent.Client
	server   *http.Server
	port     int
	wwwDir   string
	cacheDir string
	paused   map[string]bool
	speeds   map[string]*speedSample
	wsMu     sync.Mutex
	wsConns  map[*websocket.Conn]bool
	stopCh   chan struct{}
}

var (
	globalMu sync.Mutex
	state    *EngineState
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

var videoExts = map[string]string{
	".mp4":  "video/mp4",
	".m4v":  "video/mp4",
	".mov":  "video/quicktime",
	".webm": "video/webm",
	".mkv":  "video/x-matroska",
	".avi":  "video/x-msvideo",
	".ts":   "video/mp2t",
}

var defaultTrackers = [][]string{{
	"udp://tracker.opentrackr.org:1337/announce",
	"udp://open.stealth.si:80/announce",
	"udp://tracker.torrent.eu.org:451/announce",
	"udp://exodus.desync.com:6969/announce",
	"wss://tracker.openwebtorrent.com",
}}

// Start initializes the embedded BitTorrent client and local HTTP/WebSocket server.
// Returns the bound TCP port (preferring preferredPort, falling back to an ephemeral port).
func Start(cacheDir string, wwwDir string, preferredPort int) (int, error) {
	globalMu.Lock()
	defer globalMu.Unlock()

	if state != nil {
		return state.port, nil
	}

	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return 0, fmt.Errorf("mkdir cache: %w", err)
	}
	initTmdbKeyStorage(cacheDir)

	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = cacheDir
	cfg.DefaultStorage = storage.NewFileWithCompletion(cacheDir, storage.NewMapPieceCompletion())
	cfg.ListenPort = 0
	cfg.NoUpload = false
	cfg.Seed = true

	client, err := torrent.NewClient(cfg)
	if err != nil {
		return 0, fmt.Errorf("torrent client: %w", err)
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", preferredPort))
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			client.Close()
			return 0, fmt.Errorf("listen: %w", err)
		}
	}
	port := ln.Addr().(*net.TCPAddr).Port

	es := &EngineState{
		client:   client,
		port:     port,
		wwwDir:   wwwDir,
		cacheDir: cacheDir,
		paused:   make(map[string]bool),
		speeds:   make(map[string]*speedSample),
		wsConns:  make(map[*websocket.Conn]bool),
		stopCh:   make(chan struct{}),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", es.handleRequest)

	srv := &http.Server{
		Handler: mux,
	}
	es.server = srv
	state = es

	go func() {
		_ = srv.Serve(ln)
	}()
	go es.telemetryLoop()

	return port, nil
}

// Stop shuts down the local server and BitTorrent client.
func Stop() {
	globalMu.Lock()
	es := state
	state = nil
	globalMu.Unlock()

	if es == nil {
		return
	}
	close(es.stopCh)
	if es.server != nil {
		_ = es.server.Close()
	}
	if es.client != nil {
		es.client.Close()
	}
}

func (es *EngineState) handleRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	path := r.URL.Path
	switch {
	case path == "/ws":
		es.handleWS(w, r)
	case path == "/api/health":
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"platform": "ios",
			"engine":   "anacrolix/torrent",
		})
	case path == "/api/qrcode" && r.Method == http.MethodGet:
		es.handleQrCode(w)
	case path == "/api/trending" && r.Method == http.MethodGet:
		force := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 10
		}
		writeJSON(w, http.StatusOK, getTrending(force, limit))
	case path == "/api/settings/tmdb" && r.Method == http.MethodGet:
		k := getTmdbKey()
		masked := ""
		if len(k) > 6 {
			masked = k[:3] + "…" + k[len(k)-3:]
		}
		writeJSON(w, http.StatusOK, map[string]any{"configured": k != "", "masked": masked})
	case path == "/api/settings/tmdb" && r.Method == http.MethodPost:
		var body struct {
			APIKey string `json:"apiKey"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		setTmdbKey(body.APIKey)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "configured": getTmdbKey() != ""})
	case path == "/api/torrents" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, es.getTorrentSummaries())
	case path == "/api/torrents/add" && r.Method == http.MethodPost:
		es.handleAddTorrent(w, r)
	case strings.HasPrefix(path, "/api/torrents/") && strings.HasSuffix(path, "/pause") && r.Method == http.MethodPost:
		hash := extractHashSegment(path, "/api/torrents/", "/pause")
		es.setPaused(hash, true)
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
	case strings.HasPrefix(path, "/api/torrents/") && strings.HasSuffix(path, "/resume") && r.Method == http.MethodPost:
		hash := extractHashSegment(path, "/api/torrents/", "/resume")
		es.setPaused(hash, false)
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
	case strings.HasPrefix(path, "/api/torrents/") && r.Method == http.MethodDelete:
		hash := strings.TrimPrefix(path, "/api/torrents/")
		es.removeTorrent(hash)
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
	case strings.HasPrefix(path, "/api/stream/status/"):
		hash := strings.TrimPrefix(path, "/api/stream/status/")
		es.handleStreamStatus(w, hash)
	case strings.HasPrefix(path, "/stream/"):
		hash := strings.TrimPrefix(path, "/stream/")
		es.handleStream(w, r, hash)
	default:
		es.serveStatic(w, r, path)
	}
}

func getLocalLanIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok && !ipNet.IP.IsLoopback() {
				if ip4 := ipNet.IP.To4(); ip4 != nil && ip4.IsPrivate() {
					return ip4.String()
				}
			}
		}
	}
	return "127.0.0.1"
}

func (es *EngineState) handleQrCode(w http.ResponseWriter) {
	ip := getLocalLanIP()
	u := fmt.Sprintf("http://%s:%d/", ip, es.port)
	png, err := qrcode.Encode(u, qrcode.Medium, 280)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "qr encode failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"url":       u,
		"ip":        ip,
		"qrDataUrl": "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
	})
}

func (es *EngineState) handleAddTorrent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TorrentID string `json:"torrentId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.TorrentID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Missing torrentId (magnet URI or infoHash)"})
		return
	}

	input := strings.TrimSpace(body.TorrentID)
	if !strings.HasPrefix(strings.ToLower(input), "magnet:") {
		input = "magnet:?xt=urn:btih:" + input
	}

	t, err := es.client.AddMagnet(input)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	t.AddTrackers(defaultTrackers)

	// Wait briefly for metadata so title/file are ready when peers respond quickly
	select {
	case <-t.GotInfo():
		es.prioritizeVideo(t)
	case <-time.After(2500 * time.Millisecond):
		go func() {
			select {
			case <-t.GotInfo():
				es.prioritizeVideo(t)
			case <-es.stopCh:
			}
		}()
	}

	es.mu.Lock()
	es.paused[t.InfoHash().HexString()] = false
	es.mu.Unlock()

	summary := es.buildSummary(t)
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"torrent": summary,
	})
}

func (es *EngineState) prioritizeVideo(t *torrent.Torrent) {
	f := pickVideoFile(t)
	if f == nil {
		return
	}
	for _, other := range t.Files() {
		if other.Path() != f.Path() {
			other.SetPriority(torrent.PiecePriorityNone)
		}
	}
	f.SetPriority(torrent.PiecePriorityNormal)
	// Prioritize first 4MB for instant playback startup
	pieceLen := t.Info().PieceLength
	if pieceLen > 0 {
		headPieces := int((4<<20)/pieceLen) + 2
		startPiece := f.Offset() / pieceLen
		endPiece := startPiece + int64(headPieces)
		if endPiece > int64(t.NumPieces()) {
			endPiece = int64(t.NumPieces())
		}
		for i := int(startPiece); i < int(endPiece); i++ {
			t.Piece(i).SetPriority(torrent.PiecePriorityNow)
		}
	}
}

func (es *EngineState) handleStreamStatus(w http.ResponseWriter, hash string) {
	t := es.findTorrent(hash)
	if t == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Torrent not found", "isReady": false})
		return
	}
	if t.Info() == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"isReady":       false,
			"piece0Ready":   false,
			"totalDone":     0,
			"required":      3145728,
			"totalLength":   0,
			"progress":      0,
			"downloadSpeed": 0,
		})
		return
	}
	f := pickVideoFile(t)
	if f == nil {
		writeJSON(w, http.StatusOK, map[string]any{"isReady": false, "totalDone": 0, "required": 3145728})
		return
	}

	done := f.BytesCompleted()
	total := f.Length()
	req := int64(2 * 1024 * 1024)
	if total > 0 && total < req {
		req = total
	}
	piece0Ready := false
	if t.Info().PieceLength > 0 {
		firstPiece := int(f.Offset() / t.Info().PieceLength)
		if firstPiece >= 0 && firstPiece < t.NumPieces() {
			piece0Ready = t.PieceState(firstPiece).Complete
		}
	}
	isReady := (done >= req && piece0Ready) || (total > 0 && done >= total)
	pct := 0.0
	if req > 0 {
		pct = float64(done) / float64(req) * 100.0
		if pct > 100.0 {
			pct = 100.0
		}
	}
	down, _ := es.sampleSpeed(t)
	writeJSON(w, http.StatusOK, map[string]any{
		"isReady":       isReady,
		"piece0Ready":   piece0Ready,
		"totalDone":     done,
		"required":      req,
		"totalLength":   total,
		"progress":      pct,
		"downloadSpeed": down,
	})
}

func (es *EngineState) handleStream(w http.ResponseWriter, r *http.Request, hash string) {
	t := es.findTorrent(hash)
	if t == nil {
		http.Error(w, "Torrent not found", http.StatusNotFound)
		return
	}
	select {
	case <-t.GotInfo():
	case <-time.After(15 * time.Second):
		http.Error(w, "Timed out waiting for torrent metadata", http.StatusGatewayTimeout)
		return
	case <-r.Context().Done():
		return
	}

	f := pickVideoFile(t)
	if f == nil {
		http.Error(w, "No playable file in torrent", http.StatusNotFound)
		return
	}

	reader := f.NewReader()
	defer reader.Close()
	reader.SetResponsive()
	reader.SetReadahead(16 * 1024 * 1024)

	ext := strings.ToLower(filepath.Ext(f.DisplayPath()))
	if ct, ok := videoExts[ext]; ok {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Accept-Ranges", "bytes")
	http.ServeContent(w, r, filepath.Base(f.DisplayPath()), time.Time{}, reader)
}

func (es *EngineState) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	es.wsMu.Lock()
	es.wsConns[conn] = true
	es.wsMu.Unlock()

	defer func() {
		es.wsMu.Lock()
		delete(es.wsConns, conn)
		es.wsMu.Unlock()
		_ = conn.Close()
	}()

	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func (es *EngineState) telemetryLoop() {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-es.stopCh:
			return
		case <-ticker.C:
			es.wsMu.Lock()
			hasClients := len(es.wsConns) > 0
			es.wsMu.Unlock()
			if !hasClients {
				continue
			}
			payload := map[string]any{
				"type": "swarm_telemetry",
				"data": es.buildTelemetry(),
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				continue
			}

			es.wsMu.Lock()
			for c := range es.wsConns {
				if err := c.WriteMessage(websocket.TextMessage, raw); err != nil {
					_ = c.Close()
					delete(es.wsConns, c)
				}
			}
			es.wsMu.Unlock()
		}
	}
}

func (es *EngineState) buildTelemetry() map[string]any {
	torrents := es.getTorrentSummaries()
	var totalDown, totalUp float64
	for _, t := range torrents {
		if d, ok := t["downloadSpeed"].(float64); ok {
			totalDown += d
		}
		if u, ok := t["uploadSpeed"].(float64); ok {
			totalUp += u
		}
	}
	var active any
	peers := []map[string]any{}
	all := es.client.Torrents()
	if len(torrents) > 0 {
		active = torrents[0]
	}
	if len(all) > 0 {
		for i, pc := range all[0].PeerConns() {
			if i >= 20 {
				break
			}
			clientName, _ := pc.PeerClientName.Load().(string)
			if clientName == "" {
				clientName = "Torrent Peer"
			}
			peers = append(peers, map[string]any{
				"ip":            pc.RemoteAddr.String(),
				"client":        clientName,
				"downloadSpeed": 0,
				"uploadSpeed":   0,
				"isSeeder":      false,
				"isChoked":      false,
				"isUtp":         false,
			})
		}
	}

	return map[string]any{
		"global": map[string]any{
			"totalDownloadSpeed": totalDown,
			"totalUploadSpeed":   totalUp,
			"dhtNodes":           0,
		},
		"torrents":      torrents,
		"peers":         peers,
		"activeTorrent": active,
	}
}

func (es *EngineState) getTorrentSummaries() []map[string]any {
	all := es.client.Torrents()
	out := make([]map[string]any, 0, len(all))
	for _, t := range all {
		out = append(out, es.buildSummary(t))
	}
	return out
}

func (es *EngineState) buildSummary(t *torrent.Torrent) map[string]any {
	hash := t.InfoHash().HexString()
	down, up := es.sampleSpeed(t)
	st := t.Stats()

	name := t.Name()
	if name == "" {
		name = "Loading metadata (" + hash[:minInt(8, len(hash))] + ")..."
	}

	var length, done int64
	var activeFile string
	if t.Info() != nil {
		if f := pickVideoFile(t); f != nil {
			activeFile = filepath.Base(f.DisplayPath())
			length = f.Length()
			done = f.BytesCompleted()
		} else {
			length = t.Length()
			done = t.BytesCompleted()
		}
	}
	progress := 0.0
	if length > 0 {
		progress = float64(done) / float64(length)
	}

	es.mu.Lock()
	isPaused := es.paused[hash]
	es.mu.Unlock()

	return map[string]any{
		"infoHash":       hash,
		"name":           name,
		"cleanTitle":     cleanTitle(name),
		"activeFileName": activeFile,
		"progress":       progress,
		"downloadSpeed":  down,
		"uploadSpeed":    up,
		"numPeers":       st.TotalPeers,
		"numSeeds":       st.ConnectedSeeders,
		"length":         length,
		"doneBytes":      done,
		"paused":         isPaused,
	}
}

func (es *EngineState) sampleSpeed(t *torrent.Torrent) (float64, float64) {
	hash := t.InfoHash().HexString()
	st := t.Stats()
	readBytes := st.BytesReadData.Int64()
	writtenBytes := st.BytesWrittenData.Int64()
	now := time.Now()

	es.mu.Lock()
	defer es.mu.Unlock()
	s, ok := es.speeds[hash]
	if !ok {
		es.speeds[hash] = &speedSample{
			lastRead:    readBytes,
			lastWritten: writtenBytes,
			lastTime:    now,
		}
		return 0, 0
	}
	dt := now.Sub(s.lastTime).Seconds()
	if dt >= 0.4 {
		dr := float64(readBytes - s.lastRead)
		dw := float64(writtenBytes - s.lastWritten)
		if dr < 0 {
			dr = 0
		}
		if dw < 0 {
			dw = 0
		}
		s.downSpeed = dr / dt
		s.upSpeed = dw / dt
		s.lastRead = readBytes
		s.lastWritten = writtenBytes
		s.lastTime = now
	}
	return s.downSpeed, s.upSpeed
}

func (es *EngineState) findTorrent(hash string) *torrent.Torrent {
	target := strings.ToLower(strings.TrimSpace(hash))
	for _, t := range es.client.Torrents() {
		if strings.ToLower(t.InfoHash().HexString()) == target {
			return t
		}
	}
	return nil
}

func (es *EngineState) setPaused(hash string, pause bool) {
	t := es.findTorrent(hash)
	if t == nil {
		return
	}
	es.mu.Lock()
	es.paused[t.InfoHash().HexString()] = pause
	es.mu.Unlock()
	if pause {
		t.DisallowDataDownload()
	} else {
		t.AllowDataDownload()
	}
}

func (es *EngineState) removeTorrent(hash string) {
	t := es.findTorrent(hash)
	if t == nil {
		return
	}
	h := t.InfoHash().HexString()
	es.mu.Lock()
	delete(es.paused, h)
	delete(es.speeds, h)
	es.mu.Unlock()
	t.Drop()
}

func (es *EngineState) serveStatic(w http.ResponseWriter, r *http.Request, path string) {
	clean := path
	if clean == "/" || clean == "" {
		clean = "/index.html"
	}
	clean = filepath.Clean(clean)
	if strings.Contains(clean, "..") {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	fullPath := filepath.Join(es.wwwDir, clean)
	http.ServeFile(w, r, fullPath)
}

func pickVideoFile(t *torrent.Torrent) *torrent.File {
	var bestVideo *torrent.File
	var bestAny *torrent.File
	for _, f := range t.Files() {
		if bestAny == nil || f.Length() > bestAny.Length() {
			bestAny = f
		}
		ext := strings.ToLower(filepath.Ext(f.DisplayPath()))
		if _, ok := videoExts[ext]; ok {
			if bestVideo == nil || f.Length() > bestVideo.Length() {
				bestVideo = f
			}
		}
	}
	if bestVideo != nil {
		return bestVideo
	}
	return bestAny
}

var titleCleanRe = regexp.MustCompile(`(?i)\b(1080p|2160p|720p|480p|4k|x264|x265|hevc|h\.?264|h\.?265|web-?dl|webrip|bluray|bdrip|hdr|aac|dts|ac3|yts|rarbg)\b.*`)

func cleanTitle(raw string) string {
	s := strings.ReplaceAll(raw, ".", " ")
	s = strings.ReplaceAll(s, "_", " ")
	s = titleCleanRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func extractHashSegment(path, prefix, suffix string) string {
	s := strings.TrimPrefix(path, prefix)
	s = strings.TrimSuffix(s, suffix)
	return strings.Trim(s, "/")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
