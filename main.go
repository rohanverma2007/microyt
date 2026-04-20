package main

import (
	"crypto/sha1"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ---- config ----

const (
	downloadDir = "downloads"
	cacheTTL    = 1 * time.Hour
	sweepEvery  = 10 * time.Minute
	ytDlpBin    = "yt-dlp"
)

var (
	apiToken = os.Getenv("YT_API_TOKEN") // required for /api/*; empty => API disabled
	badName  = regexp.MustCompile(`[<>:"/\\|?*]`)
)

// ---- cache ----
//
// We key cached files by sha1(url|format|quality). Format on disk:
//
//   downloads/<id>.<ext>          actual audio/video
//   downloads/<id>.meta.json      {title, artist, duration, ext}
//
// The sweeper deletes anything older than cacheTTL based on mtime.

type meta struct {
	Title    string  `json:"title"`
	Artist   string  `json:"artist"`
	Duration float64 `json:"duration"` // seconds
	Ext      string  `json:"ext"`
}

type entry struct {
	ID   string
	Ext  string
	Meta meta
}

var (
	mu       sync.Mutex
	inflight = map[string]*sync.WaitGroup{} // de-dupe concurrent requests for same id
)

func cacheID(url, format, quality string) string {
	h := sha1.Sum([]byte(url + "|" + format + "|" + quality))
	return hex.EncodeToString(h[:])
}

func audioPath(id, ext string) string   { return filepath.Join(downloadDir, id+"."+ext) }
func metaPath(id string) string         { return filepath.Join(downloadDir, id+".meta.json") }
func cacheHit(id string) (entry, bool) {
	b, err := os.ReadFile(metaPath(id))
	if err != nil {
		return entry{}, false
	}
	var m meta
	if err := json.Unmarshal(b, &m); err != nil {
		return entry{}, false
	}
	if _, err := os.Stat(audioPath(id, m.Ext)); err != nil {
		return entry{}, false
	}
	// bump mtime so still-used entries don't get swept
	now := time.Now()
	_ = os.Chtimes(metaPath(id), now, now)
	_ = os.Chtimes(audioPath(id, m.Ext), now, now)
	return entry{ID: id, Ext: m.Ext, Meta: m}, true
}

// ---- yt-dlp ----

// probeMetadata calls yt-dlp --dump-json without downloading.
func probeMetadata(url string) (meta, error) {
	cmd := exec.Command(ytDlpBin, "--no-playlist", "--dump-json", "--skip-download", url)
	out, err := cmd.Output()
	if err != nil {
		return meta{}, fmt.Errorf("yt-dlp probe failed: %w", err)
	}

	var j struct {
		Title    string  `json:"title"`
		Uploader string  `json:"uploader"`
		Channel  string  `json:"channel"`
		Artist   string  `json:"artist"`
		Creator  string  `json:"creator"`
		Duration float64 `json:"duration"`
	}
	if err := json.Unmarshal(out, &j); err != nil {
		return meta{}, fmt.Errorf("parse metadata: %w", err)
	}

	artist := firstNonEmpty(j.Artist, j.Creator, j.Channel, j.Uploader)
	return meta{
		Title:    j.Title,
		Artist:   artist,
		Duration: j.Duration,
	}, nil
}

// downloadAudio downloads the URL as the given audio format+quality, writing
// to downloads/<id>.<ext>. Returns the ext actually produced.
func downloadAudio(url, id, format, quality string) (string, error) {
	ext := format // mp3/flac/wav all use their name as extension
	out := filepath.Join(downloadDir, id+"."+ext)

	args := []string{
		"--no-playlist",
		"-o", out,
		"-x", "--audio-format", format,
	}
	if format == "mp3" {
		if quality == "" {
			quality = "192K"
		}
		args = append(args, "--audio-quality", quality)
	}
	args = append(args, url)

	cmd := exec.Command(ytDlpBin, args...)
	if b, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("yt-dlp: %s", strings.TrimSpace(string(b)))
	}
	if _, err := os.Stat(out); err != nil {
		return "", fmt.Errorf("output file missing: %w", err)
	}
	return ext, nil
}

// downloadVideo handles the mp4 branch (used only by the HTML form).
func downloadVideo(url, id, quality string) (string, error) {
	ext := "mp4"
	out := filepath.Join(downloadDir, id+"."+ext)

	f := "bestvideo+bestaudio/best"
	if quality != "" && quality != "0" {
		f = fmt.Sprintf("bestvideo[height<=%s]+bestaudio/best[height<=%s]/best", quality, quality)
	}
	args := []string{"--no-playlist", "-o", out, "-f", f, "--remux-video", "mp4", url}

	cmd := exec.Command(ytDlpBin, args...)
	if b, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("yt-dlp: %s", strings.TrimSpace(string(b)))
	}
	if _, err := os.Stat(out); err != nil {
		return "", fmt.Errorf("output file missing: %w", err)
	}
	return ext, nil
}

// ---- fetchOrBuild: shared single-flight for both API and HTML paths ----

func fetchOrBuild(url, format, quality string) (entry, error) {
	id := cacheID(url, format, quality)

	if e, ok := cacheHit(id); ok {
		return e, nil
	}

	// single-flight: if another request is already building this id, wait on it
	mu.Lock()
	if wg, ok := inflight[id]; ok {
		mu.Unlock()
		wg.Wait()
		if e, ok := cacheHit(id); ok {
			return e, nil
		}
		return entry{}, fmt.Errorf("concurrent build failed")
	}
	wg := &sync.WaitGroup{}
	wg.Add(1)
	inflight[id] = wg
	mu.Unlock()

	defer func() {
		mu.Lock()
		delete(inflight, id)
		mu.Unlock()
		wg.Done()
	}()

	// metadata first (quick, no download)
	m, err := probeMetadata(url)
	if err != nil {
		return entry{}, err
	}

	// actual download
	var ext string
	if format == "mp4" {
		ext, err = downloadVideo(url, id, quality)
	} else {
		ext, err = downloadAudio(url, id, format, quality)
	}
	if err != nil {
		return entry{}, err
	}
	m.Ext = ext

	mb, _ := json.Marshal(m)
	if err := os.WriteFile(metaPath(id), mb, 0644); err != nil {
		return entry{}, fmt.Errorf("write meta: %w", err)
	}

	return entry{ID: id, Ext: ext, Meta: m}, nil
}

// ---- sweeper ----

func sweep() {
	entries, err := os.ReadDir(downloadDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-cacheTTL)
	for _, de := range entries {
		info, err := de.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(downloadDir, de.Name()))
		}
	}
}

// ---- http: api ----

func apiAuthOK(r *http.Request) bool {
	if apiToken == "" {
		return false // fail-closed when unconfigured
	}
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if !strings.HasPrefix(h, p) {
		return false
	}
	got := h[len(p):]
	return subtle.ConstantTimeCompare([]byte(got), []byte(apiToken)) == 1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func apiResolve(w http.ResponseWriter, r *http.Request) {
	if !apiAuthOK(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "post only"})
		return
	}

	var req struct {
		URL     string `json:"url"`
		Format  string `json:"format"`  // optional, default mp3
		Quality string `json:"quality"` // optional, default 192K for mp3
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	req.URL = strings.TrimSpace(req.URL)
	if !youtube(req.URL) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not a youtube url"})
		return
	}
	if req.Format == "" {
		req.Format = "mp3"
	}
	switch req.Format {
	case "mp3", "flac", "wav":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "api supports mp3/flac/wav"})
		return
	}

	e, err := fetchOrBuild(req.URL, req.Format, req.Quality)
	if err != nil {
		log.Printf("resolve failed: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	scheme := "https"
	if r.TLS == nil && !strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "http"
	}
	host := r.Host
	if fh := r.Header.Get("X-Forwarded-Host"); fh != "" {
		host = fh
	}
	streamURL := fmt.Sprintf("%s://%s/api/stream/%s.%s", scheme, host, e.ID, e.Ext)

	writeJSON(w, http.StatusOK, map[string]any{
		"id":         e.ID,
		"audio_url":  streamURL,
		"title":      e.Meta.Title,
		"artist":     e.Meta.Artist,
		"duration":   e.Meta.Duration,
		"ext":        e.Ext,
		"expires_in": int(cacheTTL.Seconds()),
	})
}

// apiStream serves cached audio by id. Does NOT delete after read — sweeper handles cleanup.
// Auth required here too, otherwise anyone with the id could fetch.
func apiStream(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/stream/")
	if name == "" || strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}

	path := filepath.Join(downloadDir, name)
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil {
		http.Error(w, "stat", http.StatusInternalServerError)
		return
	}

	// refresh mtime so an in-use entry won't be swept
	now := time.Now()
	_ = os.Chtimes(path, now, now)

	switch {
	case strings.HasSuffix(name, ".mp3"):
		w.Header().Set("Content-Type", "audio/mpeg")
	case strings.HasSuffix(name, ".flac"):
		w.Header().Set("Content-Type", "audio/flac")
	case strings.HasSuffix(name, ".wav"):
		w.Header().Set("Content-Type", "audio/wav")
	case strings.HasSuffix(name, ".mp4"):
		w.Header().Set("Content-Type", "video/mp4")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Accept-Ranges", "bytes")
	http.ServeContent(w, r, name, stat.ModTime(), f)
}

// ---- http: human html form (unchanged behavior, shares cache) ----

func home(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	page(w, "yt", homeHTML)
}

func download(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		page(w, "error", `<p>post only</p><p><a href="/">back</a></p>`)
		return
	}
	if err := r.ParseForm(); err != nil {
		page(w, "error", `<p>bad form</p><p><a href="/">back</a></p>`)
		return
	}

	url := strings.TrimSpace(r.FormValue("url"))
	format := strings.TrimSpace(r.FormValue("format"))
	quality := strings.TrimSpace(r.FormValue("quality"))

	if !youtube(url) {
		page(w, "error", `<p>bad youtube url</p><p><a href="/">back</a></p>`)
		return
	}
	switch format {
	case "mp3", "flac", "wav", "mp4":
	default:
		format = "mp3"
	}

	e, err := fetchOrBuild(url, format, quality)
	if err != nil {
		page(w, "error",
			`<p>download failed</p><pre>`+html.EscapeString(err.Error())+`</pre><p><a href="/">back</a></p>`)
		return
	}

	page(w, "done",
		`<p><a href="/downloads/`+html.EscapeString(e.ID+"."+e.Ext)+`">download `+html.EscapeString(e.Meta.Title)+`</a></p><p><a href="/">back</a></p>`)
}

// Human-facing file endpoint. Uses display filename from metadata.
// Does NOT delete after read; sweeper handles that.
func file(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/downloads/")
	if name == "" || strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		http.Error(w, "bad file", http.StatusBadRequest)
		return
	}

	path := filepath.Join(downloadDir, name)
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	// try to recover a friendly display name from sibling .meta.json
	disp := name
	id := strings.TrimSuffix(name, filepath.Ext(name))
	if b, err := os.ReadFile(metaPath(id)); err == nil {
		var m meta
		if json.Unmarshal(b, &m) == nil && m.Title != "" {
			disp = badName.ReplaceAllString(m.Title, "-") + filepath.Ext(name)
		}
	}
	if len(disp) > 200 {
		disp = disp[:200]
	}

	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, disp))
	switch filepath.Ext(name) {
	case ".mp3":
		w.Header().Set("Content-Type", "audio/mpeg")
	case ".flac":
		w.Header().Set("Content-Type", "audio/flac")
	case ".wav":
		w.Header().Set("Content-Type", "audio/wav")
	case ".mp4":
		w.Header().Set("Content-Type", "video/mp4")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	_, _ = io.Copy(w, f)
}

// ---- misc ----

func youtube(s string) bool {
	return strings.Contains(s, "youtube.com") || strings.Contains(s, "youtu.be")
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func page(w http.ResponseWriter, title, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, "<!DOCTYPE html><title>"+html.EscapeString(title)+"</title>"+body)
}

const homeHTML = `
<h1>yt</h1>

<form method="post" action="/download">
	<p>url <input name="url" size="48"></p>
	<p>
		format
		<select name="format">
			<option value="mp3">mp3</option>
			<option value="flac">flac</option>
			<option value="wav">wav</option>
			<option value="mp4">mp4</option>
		</select>
	</p>
	<p>quality <input name="quality" size="8"></p>
	<p>mp3 example: 192K</p>
	<p>mp4 example: 720</p>
	<p>leave blank for default</p>
	<p><input type="submit" value="go">
</form>
`

// ---- main ----

func main() {
	if err := os.MkdirAll(downloadDir, 0755); err != nil {
		log.Fatalf("mkdir: %v", err)
	}

	if apiToken == "" {
		log.Println("warning: YT_API_TOKEN not set — /api/* will reject all requests")
	}

	// background sweeper
	go func() {
		t := time.NewTicker(sweepEvery)
		defer t.Stop()
		for {
			sweep()
			<-t.C
		}
	}()

	http.HandleFunc("/", home)
	http.HandleFunc("/download", download)
	http.HandleFunc("/downloads/", file)
	http.HandleFunc("/api/resolve", apiResolve)
	http.HandleFunc("/api/stream/", apiStream)

	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = ":8080"
	}
	log.Printf("listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}
