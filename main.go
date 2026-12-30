package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"google.golang.org/genai"
)

// ---------------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------------

type Config struct {
	Port                         string
	SeerrURL                     string
	SeerrAPIKey                  string
	LLMAPIKey                    string
	RadarrProfile                int
	SonarrProfile                int
	LLMModel                     string
	LLMFallbackModel             string // "" disables the fallback
	SeerrLastRequestDeleteUserID int
	LogLevel                     string
}

// debugf logs only when LOG_LEVEL=debug, tagged with [DEBUG].
func debugf(format string, args ...any) {
	if cfg.LogLevel == "debug" {
		log.Printf("[DEBUG] "+format, args...)
	}
}

var geminiClient *genai.Client

var errGeminiUnavailable = errors.New("gemini returned 503 Service Unavailable")

// Cached at startup so they are not recomputed on every request.
var systemPrompt string

// Shared HTTP client — reuses connections via keep-alive.
var httpClient = &http.Client{Timeout: 10 * time.Second}

// Short-timeout client for startup checks.
var httpClientShort = &http.Client{Timeout: 5 * time.Second}

// logBuffer stores recent application logs in memory for the /logs endpoint.
type logBuffer struct {
	mu       sync.Mutex
	lines    []string
	maxLines int
}

// newLogBuffer creates a fixed-size in-memory log ring buffer.
func newLogBuffer(maxLines int) *logBuffer {
	return &logBuffer{
		lines:    make([]string, 0, maxLines),
		maxLines: maxLines,
	}
}

// Write appends log lines to the in-memory buffer and trims old entries.
func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	text := string(p)
	parts := strings.Split(text, "\n")
	for _, part := range parts {
		if part == "" {
			continue
		}
		b.lines = append(b.lines, part)
		if len(b.lines) > b.maxLines {
			b.lines = b.lines[len(b.lines)-b.maxLines:]
		}
	}

	return len(p), nil
}

// String returns the buffered log lines as plain text.
func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var sb strings.Builder
	for _, line := range b.lines {
		sb.WriteString(line)
		sb.WriteByte('\n')
	}
	return sb.String()
}

var logsBuf = newLogBuffer(1000)

const logFilePath = "/logs/seerri.log"
const logRetentionDays = 30

func defaultProfile(mediaType string) int {
	if mediaType == "tv" {
		return cfg.SonarrProfile
	}
	return cfg.RadarrProfile
}

// ---------------------------------------------------------------------------
// Domain types
// ---------------------------------------------------------------------------

type MediaIntent struct {
	Title     string `json:"title"`
	MediaType string `json:"mediaType"`         // "movie" | "tv"
	Seasons   any    `json:"seasons,omitempty"` // "all" | []int | nil
	Year      int    `json:"year,omitempty"`    // optional, used to disambiguate movies
	Actor     string `json:"actor,omitempty"`   // optional, searched by filmography so a misheard title still matches
}

type SeerrSearchResult struct {
	ID           int        `json:"id"`
	MediaType    string     `json:"mediaType"`
	Title        string     `json:"title"`        // movies
	Name         string     `json:"name"`         // tv shows
	ReleaseDate  string     `json:"releaseDate"`  // movies
	FirstAirDate string     `json:"firstAirDate"` // tv shows
	MediaInfo    *MediaInfo `json:"mediaInfo,omitempty"`
}

// normalizeTitle lowercases a title and drops punctuation and a leading "the", so
// "The Dropout" matches "Dropout" and "Coyote vs. Acme" matches "coyote vs acme".
func normalizeTitle(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		case unicode.IsSpace(r) || r == '-' || r == ':':
			b.WriteRune(' ')
		}
	}
	return strings.TrimPrefix(strings.Join(strings.Fields(b.String()), " "), "the ")
}

// sameTitle compares normalized titles ignoring spaces too, so "Misadventures"
// matches "MIS-ADVENTURES" and "Spiderman" matches "Spider-Man".
func sameTitle(normalized, title string) bool {
	return strings.ReplaceAll(normalized, " ", "") == strings.ReplaceAll(normalizeTitle(title), " ", "")
}

// label is what Siri reads out when asking which one: "Girls (2012)". withKind adds
// "film"/"series" for lists that mix both: "Resident Evil (2022 series)".
func (r *SeerrSearchResult) label(withKind bool) string {
	date, kind := r.ReleaseDate, "film"
	if r.MediaType == "tv" {
		date, kind = r.FirstAirDate, "series"
	}
	var parts []string
	if len(date) >= 4 {
		parts = append(parts, date[:4])
	}
	if withKind || len(parts) == 0 {
		parts = append(parts, kind)
	}
	return fmt.Sprintf("%s (%s)", r.displayTitle(), strings.Join(parts, " "))
}

// displayTitle returns the movie title or tv show name, whichever is set.
func (r *SeerrSearchResult) displayTitle() string {
	if r.Title != "" {
		return r.Title
	}
	return r.Name
}

type MediaInfo struct {
	ID                int            `json:"id"`
	Status            int            `json:"status"`
	Seasons           []SeasonStatus `json:"seasons,omitempty"`
	Requests          []MediaRequest `json:"requests,omitempty"` // only in the /tv/{id} response
	ServiceID         int            `json:"serviceId"`          // Sonarr/Radarr server in Seerr's settings
	ExternalServiceID int            `json:"externalServiceId"`  // series/movie ID in Sonarr/Radarr
}

type MediaRequest struct {
	Status  int            `json:"status"` // 1 = pending, 2 = approved, 3 = declined, 4 = failed, 5 = completed
	Is4k    bool           `json:"is4k"`
	Seasons []SeasonStatus `json:"seasons"`
}

type SeasonStatus struct {
	SeasonNumber int `json:"seasonNumber"`
	Status       int `json:"status"`
}

type RequestPayload struct {
	MediaType string `json:"mediaType"`
	MediaID   int    `json:"mediaId"`
	ProfileID int    `json:"profileId"`
	Seasons   any    `json:"seasons,omitempty"`
}

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

var cfg Config

// initLogFile opens the persistent log file, removes entries older than 30 days,
// and loads remaining entries into the in-memory buffer so /logs survives restarts.
func initLogFile() *os.File {
	os.MkdirAll("/logs", 0755)

	cutoff := time.Now().AddDate(0, 0, -logRetentionDays)
	var kept []string

	if data, err := os.ReadFile(logFilePath); err == nil {
		// Multi-line entries (e.g. the startup banner) only carry a timestamp
		// on their first line; continuation lines inherit that timestamp so
		// the whole entry ages out together instead of lingering forever.
		// Defaults to old since the file is append-only (oldest content first),
		// so any lines before the first parseable timestamp are stale leftovers.
		lineIsOld := true
		for _, line := range strings.Split(string(data), "\n") {
			if line == "" {
				continue
			}
			if len(line) >= 19 {
				if t, err := time.Parse("2006/01/02 15:04:05", line[:19]); err == nil {
					lineIsOld = t.Before(cutoff)
				}
			}
			if lineIsOld {
				continue
			}
			kept = append(kept, line)
		}
	}

	os.WriteFile(logFilePath, []byte(strings.Join(kept, "\n")+"\n"), 0644)

	for _, line := range kept {
		logsBuf.Write([]byte(line + "\n"))
	}

	f, err := os.OpenFile(logFilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		log.Fatalf("Failed to open log file: %v", err)
	}

	return f
}

func main() {
	llmAPIKey := os.Getenv("LLM_API_KEY")
	if llmAPIKey == "" {
		log.Fatal("Missing required environment variable: LLM_API_KEY")
	}

	cfg = Config{
		Port:                         getEnv("PORT", "4000"),
		SeerrURL:                     mustEnv("SEERR_URL"),
		SeerrAPIKey:                  mustEnv("SEERR_API_KEY"),
		LLMAPIKey:                    llmAPIKey,
		RadarrProfile:                mustEnvInt("RADARR_DEFAULT_PROFILE_ID"),
		SonarrProfile:                mustEnvInt("SONARR_DEFAULT_PROFILE_ID"),
		LLMModel:                     strings.TrimPrefix(getEnv("LLM_MODEL", "gemini-2.5-flash"), "models/"),
		SeerrLastRequestDeleteUserID: getEnvInt("SEERR_LAST_REQUEST_DELETE_USER_ID", 0),
		LogLevel:                     strings.ToLower(getEnv("LOG_LEVEL", "info")),
	}
	cfg.LLMFallbackModel = strings.TrimPrefix(getEnv("LLM_FALLBACK_MODEL", "gemini-3.5-flash-lite"), "models/")
	if strings.EqualFold(cfg.LLMFallbackModel, "none") || cfg.LLMFallbackModel == cfg.LLMModel {
		cfg.LLMFallbackModel = ""
	}

	// Cache system prompt once — same for every request.
	systemPrompt = baseSystemPrompt(time.Now().Year())

	var err error
	// DisableKeepAlives: Gemini calls are infrequent, and a pooled connection left idle
	// for hours gets silently dropped by NAT/firewalls in between, causing the next
	// request to hang until its context deadline. A fresh connection per call avoids that.
	//
	// The SDK makes one attempt per call unless RetryOptions is set. Keep it that way:
	// retries count against the free-tier quota, so extractMediaIntent decides on them.
	geminiClient, err = genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:     cfg.LLMAPIKey,
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}},
		// The SDK defaults to v1; stay on the version verifyGeminiModel checks.
		HTTPOptions: genai.HTTPOptions{APIVersion: "v1beta"},
	})
	if err != nil {
		log.Fatalf("Failed to init Gemini client: %v", err)
	}

	logFile := initLogFile()
	log.SetOutput(io.MultiWriter(os.Stdout, logsBuf, logFile))

	log.Printf(`
 ____________________________
|   ___                  _   |
|  / __| ___ ___ _ _ _ _(_)  |
|  \__ \/ -_) -_) '_| '_| |  |
|  |___/\___\___|_| |_| |_|  |
|____________________________|
 
  Version:  1.1.0
  Port:     %s
  Model:    %s
  Fallback: %s
  Seerr:    %s
  Radarr:   profile %d
  Sonarr:   profile %d
  User ID:  %s

`, cfg.Port, cfg.LLMModel, func() string {
		if cfg.LLMFallbackModel == "" {
			return "none"
		}
		return cfg.LLMFallbackModel
	}(), cfg.SeerrURL, cfg.RadarrProfile, cfg.SonarrProfile, func() string {
		if cfg.SeerrLastRequestDeleteUserID > 0 {
			label := strconv.Itoa(cfg.SeerrLastRequestDeleteUserID)
			if name := fetchSeerrUsername(cfg.SeerrLastRequestDeleteUserID); name != "" {
				label += " (" + name + ")"
			}
			return label
		}
		return "any"
	}())

	go verifyGeminiModel(cfg.LLMAPIKey, cfg.LLMModel)
	if cfg.LLMFallbackModel != "" {
		go verifyGeminiModel(cfg.LLMAPIKey, cfg.LLMFallbackModel)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/request", handleRequest)
	mux.HandleFunc("/api/confirm", handleConfirm)
	mux.HandleFunc("/api/delete", handleDelete)
	mux.HandleFunc("/logs", handleLogs)
	mux.HandleFunc("/logs/raw", handleLogsRaw)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/seerri.png", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "assets/seerri.png")
	})

	if err := http.ListenAndServe(":"+cfg.Port, corsMiddleware(mux)); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}

// ---------------------------------------------------------------------------
// HTTP handler – request
// ---------------------------------------------------------------------------

type RequestResponse struct {
	Message   string `json:"message"`
	Title     string `json:"title,omitempty"`
	MediaType string `json:"mediaType,omitempty"`
	Seasons   any    `json:"seasons,omitempty"`
	ProfileID int    `json:"profileId,omitempty"`
	SeerrID   int    `json:"seerrId,omitempty"`

	// Set when confirmIfUnsure was requested and the match is a guess.
	// Options are labels like "The Mummy (1999)"; send the chosen one to /api/confirm.
	NeedsConfirmation bool     `json:"needsConfirmation"`
	Options           []string `json:"options,omitempty"`
}

// retryInRe pulls the wait time out of Gemini's 429 message ("Please retry in 40.43s.").
var retryInRe = regexp.MustCompile(`retry in ([\d.]+)s`)

// resolveMedia extracts intent via LLM, searches Seerr, and returns the best match.
// On failure it writes the error response and returns nil — callers should return immediately.
//
// When the pick is a guess (no exact title match, several exact matches, or a
// movie/tv type correction), the ranked candidates are returned too, best guess first;
// they are nil when the match is certain.
func resolveMedia(ctx context.Context, w http.ResponseWriter, prompt string) (MediaIntent, *SeerrSearchResult, []SeerrSearchResult) {
	intent, err := extractMediaIntent(ctx, prompt)
	if err != nil {
		log.Printf("ERROR extractMediaIntent: %v", err)

		errMsg := "Failed to extract media intent."
		statusCode := http.StatusInternalServerError
		if isGeminiRateLimit(err) {
			errMsg = "Gemini rate limit exceeded."
			if m := retryInRe.FindStringSubmatch(err.Error()); m != nil {
				if secs, perr := strconv.ParseFloat(m[1], 64); perr == nil {
					errMsg = fmt.Sprintf("Gemini rate limit exceeded. Try again in %ds.", int(math.Ceil(secs)))
				}
			}
			statusCode = http.StatusTooManyRequests
		} else if errors.Is(err, errGeminiUnavailable) {
			errMsg = "Gemini is overloaded right now. Please try again in a minute."
			statusCode = http.StatusServiceUnavailable
		} else if strings.Contains(err.Error(), "deadline exceeded") {
			errMsg = "Gemini took too long to respond. Please try again."
		} else if strings.Contains(err.Error(), "missing required fields") {
			errMsg = fmt.Sprintf("Couldn't identify a movie or show titled %q.", prompt)
			statusCode = http.StatusUnprocessableEntity
		}

		log.Printf("Responded %d: %s", statusCode, errMsg)
		log.Println("────────────────────────────────────────")
		respondWithError(w, errMsg, statusCode)
		return MediaIntent{}, nil, nil
	}

	actorLog := ""
	if intent.Actor != "" {
		actorLog = " Actor:" + intent.Actor
	}
	if intent.MediaType == "movie" {
		if intent.Year > 0 {
			log.Printf("Extracted: {Title:%s MediaType:%s Year:%d%s}", intent.Title, intent.MediaType, intent.Year, actorLog)
		} else {
			log.Printf("Extracted: {Title:%s MediaType:%s%s}", intent.Title, intent.MediaType, actorLog)
		}
	} else {
		log.Printf("Extracted: {Title:%s MediaType:%s Seasons:%v%s}", intent.Title, intent.MediaType, intent.Seasons, actorLog)
	}

	if intent.Actor != "" {
		if r, candidates := matchByActor(intent); r != nil {
			// Reply with the matched title, not the misheard one.
			intent.Title = r.displayTitle()
			return intent, r, candidates
		}
	}

	searchResults, err := searchSeerr(intent.Title)
	if err != nil {
		log.Printf("ERROR searchSeerr: %v", err)
		log.Println("────────────────────────────────────────")
		respondWithError(w, "Failed to search Seerr", http.StatusInternalServerError)
		return MediaIntent{}, nil, nil
	}
	if len(searchResults) == 0 {
		log.Println("────────────────────────────────────────")
		respondWithError(w, "Media not found", http.StatusNotFound)
		return MediaIntent{}, nil, nil
	}

	for i := range searchResults {
		if i >= 5 {
			debugf("Search results: ... (%d more)", len(searchResults)-5)
			break
		}
		r := &searchResults[i]
		debugf("Search results[%d]: ID=%d MediaType=%s Title=%q", i, r.ID, r.MediaType, r.displayTitle())
	}

	// Year match takes priority — run before type match.
	if intent.MediaType == "movie" && intent.Year > 0 {
		for i := range searchResults {
			r := &searchResults[i]
			if r.MediaType != "movie" || r.ReleaseDate == "" {
				continue
			}
			t, err := time.Parse("2006-01-02", r.ReleaseDate)
			if err != nil {
				continue
			}
			if t.Year() == intent.Year {
				log.Printf("Matched movie by year %d: ID=%d", intent.Year, r.ID)
				return intent, r, nil
			}
		}
	}

	// Pick most recent movie by release date. Spaces ensure whole-word matching.
	promptLower := " " + strings.ToLower(prompt) + " "
	if intent.MediaType == "movie" &&
		(strings.Contains(promptLower, " last ") ||
			strings.Contains(promptLower, " latest ") ||
			strings.Contains(promptLower, " newest ")) {

		var latest *SeerrSearchResult
		var latestTime time.Time
		for i := range searchResults {
			r := &searchResults[i]
			if r.MediaType != "movie" || r.ReleaseDate == "" {
				continue
			}
			t, err := time.Parse("2006-01-02", r.ReleaseDate)
			if err != nil {
				continue
			}
			if latest == nil || t.After(latestTime) {
				latest = r
				latestTime = t
			}
		}
		if latest != nil {
			log.Printf("Selected latest movie by date: ID=%d", latest.ID)
			return intent, latest, nil
		}
	}

	// Exact title match among the top results beats popularity order: "Girls" should
	// pick Girls, not Gilmore Girls. Limited to the top 5 so an obscure same-named
	// title buried deep in the results can't win over what the user most likely meant.
	want := normalizeTitle(intent.Title)
	var exact []SeerrSearchResult
	for i := range searchResults {
		if i >= 5 {
			break
		}
		r := searchResults[i]
		if r.MediaType == intent.MediaType && sameTitle(want, r.displayTitle()) {
			exact = append(exact, r)
		}
	}
	if len(exact) == 1 {
		if exact[0].ID != firstOfType(searchResults, intent.MediaType).ID {
			log.Printf("Matched exact title: ID=%d Title=%q", exact[0].ID, exact[0].displayTitle())
		}
		return intent, &exact[0], nil
	}
	if len(exact) > 1 {
		return intent, &exact[0], capCandidates(exact)
	}

	// No exact title: first result of the right type is only a guess.
	if r := firstOfType(searchResults, intent.MediaType); r != nil {
		var sameType []SeerrSearchResult
		for _, c := range searchResults {
			if c.MediaType == intent.MediaType {
				sameType = append(sameType, c)
			}
		}
		related := relatedResults(want, sameType)
		if len(related) == 1 {
			// Only one result shares a word with the title ("Dune" for "Dune: Part
			// One", "Wild Horse Nine" for "Wild Horse 9"): no point asking.
			log.Printf("Only related result: ID=%d Title=%q", related[0].ID, related[0].displayTitle())
			return intent, &related[0], nil
		}
		if len(related) > 1 {
			return intent, &related[0], capCandidates(related)
		}
		return intent, r, capCandidates(sameType)
	}

	// LLM may have misclassified movie vs. tv. Fall back to the top
	// search result (TMDB orders by relevance) and correct the type.
	var media []SeerrSearchResult
	for _, c := range searchResults {
		if c.MediaType == "movie" || c.MediaType == "tv" {
			media = append(media, c)
		}
	}
	if len(media) > 0 {
		r := &media[0]
		debugf("No %s match; falling back to top result: ID=%d MediaType=%s Title=%q", intent.MediaType, r.ID, r.MediaType, r.displayTitle())
		intent.MediaType = r.MediaType
		// Only the type was wrong: an exact title is still a sure match.
		if sameTitle(want, r.displayTitle()) {
			return intent, r, nil
		}
		return intent, r, capCandidates(media)
	}

	log.Println("────────────────────────────────────────")
	respondWithError(w, "Sorry, I couldn't find that media.", http.StatusNotFound)
	return MediaIntent{}, nil, nil
}

// matchByActor looks for the title in the actor's filmography, so a misheard title
// still lands: "Bigger with Tom Cruise" finds Digger. Returns nil to fall back to
// the normal title search when the actor or a close enough title isn't found.
func matchByActor(intent MediaIntent) (*SeerrSearchResult, []SeerrSearchResult) {
	person, err := findPerson(intent.Actor)
	if err != nil {
		log.Printf("ERROR findPerson: %v", err)
		return nil, nil
	}
	if person == nil {
		log.Printf("Actor %q not found; searching by title", intent.Actor)
		return nil, nil
	}
	credits, err := fetchPersonCredits(person.ID)
	if err != nil {
		log.Printf("ERROR fetchPersonCredits: %v", err)
		return nil, nil
	}

	type scored struct {
		r     SeerrSearchResult
		score float64
	}
	want := normalizeTitle(intent.Title)
	seen := map[int]bool{}
	var best []scored
	for _, c := range credits {
		if c.MediaType != intent.MediaType || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		if intent.Year > 0 {
			date := c.ReleaseDate
			if c.MediaType == "tv" {
				date = c.FirstAirDate
			}
			if len(date) < 4 || date[:4] != strconv.Itoa(intent.Year) {
				continue
			}
		}
		if s := titleSimilarity(want, normalizeTitle(c.displayTitle())); s >= 0.6 {
			best = append(best, scored{c, s})
		}
	}
	if len(best) == 0 {
		log.Printf("No title close to %q in %s's credits; searching by title", intent.Title, person.Name)
		return nil, nil
	}
	sort.SliceStable(best, func(i, j int) bool { return best[i].score > best[j].score })

	top := best[0]
	log.Printf("Matched via %s's credits: %q (score %.2f)", person.Name, top.r.displayTitle(), top.score)
	// A runner-up nearly as close (Top Gun vs. Top Gun: Maverick) means ask.
	var candidates []SeerrSearchResult
	if len(best) > 1 && best[1].score >= top.score-0.1 {
		for _, b := range best {
			if b.score >= top.score-0.1 {
				candidates = append(candidates, b.r)
			}
		}
		candidates = capCandidates(candidates)
	}
	return &top.r, candidates
}

// titleSimilarity is 1 minus the edit distance over the longer title's length:
// "bigger" vs. "digger" is 0.83, identical titles are 1.
func titleSimilarity(a, b string) float64 {
	ra, rb := []rune(a), []rune(b)
	longer := max(len(ra), len(rb))
	if longer == 0 {
		return 1
	}
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return 1 - float64(prev[len(rb)])/float64(longer)
}

// titleFillerWords are too common to show two titles are related.
var titleFillerWords = map[string]bool{
	"a": true, "an": true, "the": true, "of": true, "and": true, "in": true,
	"on": true, "to": true, "for": true, "part": true, "one": true, "two": true,
}

// relatedResults keeps the results whose title shares a real word with want (a
// normalized title), dropping unrelated hits like Ramayana for "Dune: Part One".
func relatedResults(want string, results []SeerrSearchResult) []SeerrSearchResult {
	words := map[string]bool{}
	for _, w := range strings.Fields(want) {
		if !titleFillerWords[w] {
			words[w] = true
		}
	}
	var related []SeerrSearchResult
	for _, r := range results {
		for _, w := range strings.Fields(normalizeTitle(r.displayTitle())) {
			if words[w] {
				related = append(related, r)
				break
			}
		}
	}
	return related
}

// firstOfType returns the first search result of the given media type, or nil.
func firstOfType(results []SeerrSearchResult, mediaType string) *SeerrSearchResult {
	for i := range results {
		if results[i].MediaType == mediaType {
			return &results[i]
		}
	}
	return nil
}

// capCandidates keeps the confirmation list short enough for Siri to read out.
func capCandidates(c []SeerrSearchResult) []SeerrSearchResult {
	if len(c) > 4 {
		return c[:4]
	}
	return c
}

// isDeleteLastRequest detects "last request" / "latest request" prompts.
func isDeleteLastRequest(promptLower string) bool {
	return strings.Contains(promptLower, "last request") ||
		strings.Contains(promptLower, "latest request")
}

func handleRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondWithError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var reqBody struct {
		Prompt string `json:"prompt"`
		// ConfirmIfUnsure: when the match is a guess, return numbered options instead
		// of requesting; the client then calls /api/confirm with the chosen token.
		ConfirmIfUnsure bool `json:"confirmIfUnsure"`
	}
	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil || reqBody.Prompt == "" {
		respondWithError(w, "Prompt is required", http.StatusBadRequest)
		return
	}

	log.Printf("Received prompt: %q", reqBody.Prompt)

	// Detached from the client: Siri drops the connection after ~11s even though the
	// request should still go through (getting it into Seerr matters more than the reply).
	intent, matched, candidates := resolveMedia(context.WithoutCancel(r.Context()), w, reqBody.Prompt)
	if matched == nil {
		return
	}

	if reqBody.ConfirmIfUnsure && candidates != nil {
		mixed := false
		for _, c := range candidates {
			mixed = mixed || c.MediaType != candidates[0].MediaType
		}
		var labels []string
		pending := map[string]pendingChoice{}
		for _, c := range candidates {
			label := c.label(mixed)
			if _, dup := pending[label]; dup {
				label = fmt.Sprintf("%s [%d]", label, c.ID)
			}
			pending[label] = pendingChoice{
				Prompt:    reqBody.Prompt,
				Intent:    intent,
				MediaType: c.MediaType,
				SeerrID:   c.ID,
				Title:     c.displayTitle(),
			}
			labels = append(labels, label)
		}
		storePendingChoices(pending)
		log.Printf("Not sure which one, asking: %s", strings.Join(labels, " | "))
		log.Println("────────────────────────────────────────")
		respondWithJSON(w, http.StatusOK, RequestResponse{
			Message:           "Which one did you mean?",
			NeedsConfirmation: true,
			Options:           labels,
		})
		return
	}

	processRequest(w, reqBody.Prompt, intent, matched)
}

// pendingChoice is what /api/confirm needs to finish a request once the user has
// picked an option. Kept server-side, keyed by the option label, so the Shortcut
// only has to send back the text of the chosen item.
type pendingChoice struct {
	Prompt    string
	Intent    MediaIntent
	MediaType string
	SeerrID   int
	Title     string
	expires   time.Time
}

var (
	pendingMu      sync.Mutex
	pendingChoices = map[string]pendingChoice{}
)

const pendingChoiceTTL = 15 * time.Minute

func storePendingChoices(choices map[string]pendingChoice) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	now := time.Now()
	for label, c := range pendingChoices {
		if now.After(c.expires) {
			delete(pendingChoices, label)
		}
	}
	for label, c := range choices {
		c.expires = now.Add(pendingChoiceTTL)
		pendingChoices[label] = c
	}
}

func takePendingChoice(label string) (pendingChoice, bool) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	c, ok := pendingChoices[label]
	if !ok || time.Now().After(c.expires) {
		return pendingChoice{}, false
	}
	return c, true
}

func handleConfirm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondWithError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var reqBody struct {
		Choice string `json:"choice"`
	}
	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil || reqBody.Choice == "" {
		respondWithError(w, "Choice is required", http.StatusBadRequest)
		return
	}
	t, ok := takePendingChoice(strings.TrimSpace(reqBody.Choice))
	if !ok {
		log.Printf("Unknown or expired choice: %q", reqBody.Choice)
		log.Println("────────────────────────────────────────")
		respondWithError(w, "That choice has expired. Please ask again.", http.StatusNotFound)
		return
	}

	log.Printf("Confirmed: %q → %s [%s] ID=%d", t.Prompt, t.Title, t.MediaType, t.SeerrID)

	// Re-search to get the current media status (already requested/available).
	results, err := searchSeerr(t.Title)
	if err != nil {
		log.Printf("ERROR searchSeerr: %v", err)
		log.Println("────────────────────────────────────────")
		respondWithError(w, "Failed to search Seerr", http.StatusInternalServerError)
		return
	}
	var matched *SeerrSearchResult
	for i := range results {
		if results[i].ID == t.SeerrID && results[i].MediaType == t.MediaType {
			matched = &results[i]
			break
		}
	}
	if matched == nil {
		log.Printf("Confirmed media ID=%d not found when searching %q", t.SeerrID, t.Title)
		log.Println("────────────────────────────────────────")
		respondWithError(w, "Sorry, I couldn't find that media anymore.", http.StatusNotFound)
		return
	}

	intent := t.Intent
	intent.Title = t.Title
	intent.MediaType = t.MediaType
	processRequest(w, t.Prompt, intent, matched)
}

// processRequest applies season overrides and status checks, then requests the
// matched media in Seerr and writes the response.
func processRequest(w http.ResponseWriter, prompt string, intent MediaIntent, matched *SeerrSearchResult) {
	// Pad with spaces for whole-word matching.
	promptLower := " " + strings.ToLower(prompt) + " "

	// Memoized TV detail lookup — several checks below need per-season
	// status but should only hit Seerr once per request.
	var (
		tvDetailFetched bool
		tvShow          tvDetail
		tvDetailErr     error
	)
	getTVDetail := func() (tvDetail, error) {
		if !tvDetailFetched {
			tvShow, tvDetailErr = fetchTVDetail(matched.ID)
			tvDetailFetched = true
		}
		return tvShow, tvDetailErr
	}

	// Override LLM for "last / latest / newest / current" TV season queries.
	if intent.MediaType == "tv" &&
		(strings.Contains(promptLower, " last ") ||
			strings.Contains(promptLower, " latest ") ||
			strings.Contains(promptLower, " newest ") ||
			strings.Contains(promptLower, " current ") ||
			strings.Contains(promptLower, " currently running ")) {

		show, err := getTVDetail()
		if err == nil && show.TotalSeasons > 0 {
			intent.Seasons = []int{show.TotalSeasons}
			log.Printf("Override: last season → %d", show.TotalSeasons)
		}
	}

	// Override LLM for "next season" — find the lowest season not yet
	// requested/available and request that one (filling gaps before
	// advancing past the highest known season).
	if intent.MediaType == "tv" && strings.Contains(promptLower, " next ") {
		show, err := getTVDetail()
		total, have := show.TotalSeasons, show.seasonStatuses()

		if err != nil || total <= 0 {
			total = len(have) + 1
		}

		next := 0
		for s := 1; s <= total; s++ {
			if have[s] == 0 {
				next = s
				break
			}
		}
		if next == 0 {
			next = total + 1
		}

		intent.Seasons = []int{next}
		log.Printf("Override: next season → %d", next)
	}

	// Check existing status.
	if matched.MediaInfo != nil {
		status := matched.MediaInfo.Status
		var alreadyMsg string
		switch {
		case status == 6:
			alreadyMsg = fmt.Sprintf("%s is blocklisted.", intent.Title)
		case intent.MediaType == "tv" && status >= 2 && status <= 5:
			// The show's own status says nothing about which seasons it covers, so
			// compare season by season and request only what's missing.
			show, err := getTVDetail()
			if err != nil {
				log.Printf("ERROR fetchTVDetail: %v", err)
				log.Println("────────────────────────────────────────")
				respondWithError(w, fmt.Sprintf("Couldn't check which seasons of %s you have, so nothing was requested.", intent.Title), http.StatusBadGateway)
				return
			}
			var missing []int
			missing, alreadyMsg = missingSeasons(intent, show)
			if alreadyMsg == "" {
				intent.Seasons = missing
			}
		case status == 5:
			alreadyMsg = fmt.Sprintf("%s is already available.", intent.Title)
		case status == 3:
			alreadyMsg = fmt.Sprintf("%s has already been requested.", intent.Title)
		case status == 2:
			alreadyMsg = fmt.Sprintf("%s is pending approval.", intent.Title)
		}
		if alreadyMsg != "" {
			log.Println(alreadyMsg)
			log.Println("────────────────────────────────────────")
			respondWithJSON(w, http.StatusOK, RequestResponse{
				Message:   alreadyMsg,
				Title:     intent.Title,
				MediaType: intent.MediaType,
				Seasons:   intent.Seasons,
				SeerrID:   matched.ID,
			})
			return
		}
	}

	profileID, err := requestMedia(intent, matched.ID)
	if err != nil {
		log.Printf("ERROR requestMedia: %v", err)
		log.Println("────────────────────────────────────────")
		respondWithError(w, "Failed to request media", http.StatusInternalServerError)
		return
	}

	successMsg := fmt.Sprintf("%s requested successfully.", intent.Title)
	if intent.MediaType == "tv" && intent.Seasons != nil {
		if seasons, ok := toIntSlice(intent.Seasons); ok {
			successMsg = fmt.Sprintf("Requested %s of %s.", formatSeasons(seasons), intent.Title)
		}
	}

	log.Println(successMsg)
	log.Println("────────────────────────────────────────")
	respondWithJSON(w, http.StatusOK, RequestResponse{
		Message:   successMsg,
		Title:     intent.Title,
		MediaType: intent.MediaType,
		Seasons:   intent.Seasons,
		ProfileID: profileID,
		SeerrID:   matched.ID,
	})
}

// missingSeasons returns the wanted seasons that are neither requested nor available
// yet. When there are none, message says why.
func missingSeasons(intent MediaIntent, show tvDetail) (missing []int, message string) {
	all := intent.Seasons == "all"
	exists := map[int]bool{}
	var wanted []int
	for _, s := range show.Seasons {
		exists[s.SeasonNumber] = true
		// Like Seerr, "all" leaves out specials and seasons without episodes.
		if all && s.SeasonNumber > 0 && s.EpisodeCount > 0 {
			wanted = append(wanted, s.SeasonNumber)
		}
	}
	if !all {
		var ok bool
		if wanted, ok = toIntSlice(intent.Seasons); !ok {
			wanted = []int{1} // same default as requestMedia
		}
	}

	have := show.seasonStatuses()
	var unknown []int
	available, pending := true, true
	for _, n := range wanted {
		switch {
		case have[n] != 0:
			available = available && have[n] == 5
			pending = pending && have[n] == 2
		case len(exists) > 0 && !exists[n]:
			unknown = append(unknown, n)
		default:
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return missing, ""
	}
	if len(unknown) > 0 {
		return nil, fmt.Sprintf("%s doesn't have %s yet.", intent.Title, formatSeasons(unknown))
	}

	subject, is, has := "", "are", "have"
	switch {
	case len(wanted) == 0:
		return nil, fmt.Sprintf("%s has no seasons to request yet.", intent.Title)
	case all:
		subject = fmt.Sprintf("All seasons of %s", intent.Title)
	default:
		subject = fmt.Sprintf("%s %s", intent.Title, formatSeasons(wanted))
		if len(wanted) == 1 {
			is, has = "is", "has"
		}
	}
	switch {
	case available:
		return nil, fmt.Sprintf("%s %s already available.", subject, is)
	case pending:
		return nil, fmt.Sprintf("%s %s pending approval.", subject, is)
	}
	return nil, fmt.Sprintf("%s %s already been requested.", subject, has)
}

// ---------------------------------------------------------------------------
// HTTP handler – delete (removes from Sonarr/Radarr via Seerr)
// ---------------------------------------------------------------------------

type DeleteResponse struct {
	Message   string `json:"message"`
	Title     string `json:"title,omitempty"`
	MediaType string `json:"mediaType,omitempty"`
	SeerrID   int    `json:"seerrId,omitempty"`
}

func handleDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondWithError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var reqBody struct {
		Prompt string `json:"prompt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil || reqBody.Prompt == "" {
		respondWithError(w, "Prompt is required", http.StatusBadRequest)
		return
	}

	log.Printf("Received delete prompt: %q", reqBody.Prompt)

	promptLower := strings.ToLower(reqBody.Prompt)

	// "Delete last request" / "delete latest request" — queries Seerr directly, no LLM needed.
	if isDeleteLastRequest(promptLower) {
		last, err := fetchLatestSeerrRequest()
		if err != nil {
			log.Printf("ERROR fetchLatestSeerrRequest: %v", err)
			log.Println("────────────────────────────────────────")
			respondWithError(w, "No recent request found in Seerr.", http.StatusNotFound)
			return
		}

		log.Printf("Latest request: id=%d title=%q mediaType=%s seerrMediaID=%d status=%d seasons=%v",
			last.RequestID, last.Title, last.MediaType, last.MediaID, last.MediaStatus, last.Seasons)

		// A TV request for some seasons of a show that has other seasons too must only
		// remove those seasons — the whole-media delete below would wipe the entire series.
		if last.MediaType == "tv" && len(last.Seasons) > 0 {
			_, others, _, err := seasonsInUse(last.TmdbID, last.MediaID, last.Seasons)
			if err != nil {
				log.Printf("ERROR checking other seasons of %q: %v", last.Title, err)
				log.Println("────────────────────────────────────────")
				respondWithError(w, fmt.Sprintf("Couldn't check which seasons of %s you have, so nothing was deleted.", last.Title), http.StatusBadGateway)
				return
			}
			if len(others) > 0 {
				log.Printf("Other seasons %v of %q are kept; removing only %v", others, last.Title, last.Seasons)
				executeSeasonDelete(w, seasonDeleteTarget{
					Title:       last.Title,
					MediaID:     last.MediaID,
					MediaStatus: last.MediaStatus,
					TmdbID:      last.TmdbID,
					Seasons:     last.Seasons,
					ServiceID:   last.ServiceID,
					ExternalID:  last.ExternalID,
					RequestIDs:  []int{last.RequestID},
				})
				return
			}
		}

		intent := MediaIntent{Title: last.Title, MediaType: last.MediaType}
		matched := &SeerrSearchResult{
			MediaInfo: &MediaInfo{
				ID:     last.MediaID,
				Status: last.MediaStatus,
			},
		}

		executeDelete(w, intent, matched)
		return
	}

	// Normal delete flow — resolve via LLM.
	// Detached from the client: Siri can drop the connection while Gemini is still
	// working, and the delete should still finish.
	intent, matched, candidates := resolveMedia(context.WithoutCancel(r.Context()), w, reqBody.Prompt)
	if matched == nil {
		return
	}

	// Several titles fit ("Matchbox" is three films): only the ones in Seerr can be
	// deleted, so pick that one, or ask for the year when more than one is.
	if len(candidates) > 1 {
		var inSeerr []SeerrSearchResult
		for _, c := range candidates {
			if c.MediaInfo != nil && c.MediaInfo.ID != 0 {
				inSeerr = append(inSeerr, c)
			}
		}
		switch {
		case len(inSeerr) == 1:
			matched = &inSeerr[0]
			intent.Title = matched.displayTitle()
			intent.MediaType = matched.MediaType
			log.Printf("Matched the only one in Seerr: ID=%d Title=%q", matched.ID, intent.Title)
		case len(inSeerr) > 1:
			mixed := false
			for _, c := range inSeerr {
				mixed = mixed || c.MediaType != inSeerr[0].MediaType
			}
			var labels []string
			for _, c := range inSeerr {
				labels = append(labels, c.label(mixed))
			}
			msg := fmt.Sprintf("You have more than one %s: %s. Say the year to pick one.", intent.Title, strings.Join(labels, ", "))
			log.Println(msg)
			log.Println("────────────────────────────────────────")
			respondWithJSON(w, http.StatusOK, DeleteResponse{Message: msg, Title: intent.Title, MediaType: intent.MediaType})
			return
		}
	}

	// The search result ID is the TMDB/TVDB ID; the media endpoint needs Seerr's own ID.
	if matched.MediaInfo == nil || matched.MediaInfo.ID == 0 {
		log.Printf("%s (ID=%d) has no active entry in Seerr — nothing to remove", intent.Title, matched.ID)
		log.Println("────────────────────────────────────────")
		respondWithJSON(w, http.StatusNotFound, DeleteResponse{
			Message:   fmt.Sprintf("%s exists but has no active entry in Seerr — nothing to remove.", intent.Title),
			Title:     intent.Title,
			MediaType: intent.MediaType,
			SeerrID:   matched.ID,
		})
		return
	}

	// "Remove Girls season 3" — only touch the named seasons, unless they are all the
	// seasons in use, in which case removing the whole show is the same thing.
	if intent.MediaType == "tv" {
		if seasons, ok := toIntSlice(intent.Seasons); ok {
			title := matched.displayTitle()
			targeted, others, requests, err := seasonsInUse(matched.ID, matched.MediaInfo.ID, seasons)
			if err != nil {
				log.Printf("ERROR checking seasons of %q: %v", title, err)
				log.Println("────────────────────────────────────────")
				respondWithError(w, fmt.Sprintf("Couldn't check which seasons of %s you have, so nothing was deleted.", title), http.StatusBadGateway)
				return
			}
			if len(targeted) == 0 {
				msg := fmt.Sprintf("You don't have %s of %s.", formatSeasons(seasons), title)
				log.Println(msg)
				log.Println("────────────────────────────────────────")
				respondWithJSON(w, http.StatusOK, DeleteResponse{Message: msg, Title: title, MediaType: "tv", SeerrID: matched.ID})
				return
			}
			if len(others) > 0 {
				want := map[int]bool{}
				for _, n := range targeted {
					want[n] = true
				}
				var requestIDs []int
				for id, rs := range requests {
					within := len(rs) > 0
					for _, n := range rs {
						within = within && want[n]
					}
					if within {
						requestIDs = append(requestIDs, id)
					} else {
						debugf("Keeping Seerr request %d (seasons %v)", id, rs)
					}
				}
				log.Printf("Other seasons %v of %q are kept; removing only %v (requests %v)", others, title, targeted, requestIDs)
				executeSeasonDelete(w, seasonDeleteTarget{
					Title:       title,
					MediaID:     matched.MediaInfo.ID,
					MediaStatus: matched.MediaInfo.Status,
					TmdbID:      matched.ID,
					Seasons:     targeted,
					ServiceID:   matched.MediaInfo.ServiceID,
					ExternalID:  matched.MediaInfo.ExternalServiceID,
					RequestIDs:  requestIDs,
				})
				return
			}
		}
	}

	executeDelete(w, intent, matched)
}

// executeDelete removes files from Sonarr/Radarr and cleans up the Seerr entry.
func executeDelete(w http.ResponseWriter, intent MediaIntent, matched *SeerrSearchResult) {
	seerrMediaID := matched.MediaInfo.ID

	// Seerr statuses: 2=Pending, 3=Processing, 4=Partially Available, 5=Available, 6=Blocklisted, 7=Deleted
	// Status 2 (Pending) hasn't been pushed to Radarr/Sonarr yet, so there's nothing to remove there.
	// Everything from Processing onward already has an *arr entry — the file-delete call is what
	// actually tells Seerr to remove that entry from Radarr/Sonarr, whether or not a file exists yet.
	pushedToArr := matched.MediaInfo.Status >= 3

	if pushedToArr {
		if err := removeFromArr(seerrMediaID, intent.MediaType); err != nil {
			log.Printf("ERROR removeFromArr: %v — will still attempt Seerr cleanup", err)
		}
	} else {
		log.Printf("Status=%d — not yet pushed to %s, skipping file/entry deletion", matched.MediaInfo.Status, arrName(intent.MediaType))
	}

	// Always clean up Seerr entry. Falls back to per-request deletion if full clear fails.
	if err := clearSeerrMedia(seerrMediaID); err != nil {
		log.Printf("WARNING: clearSeerrMedia failed: %v — falling back to request deletion", err)
		requestIDs, err := findRequestIDsForMedia(seerrMediaID)
		if err != nil {
			log.Printf("WARNING: could not look up request IDs for media %d: %v", seerrMediaID, err)
		} else {
			for _, reqID := range requestIDs {
				if err := deleteSeerrRequest(reqID); err != nil {
					log.Printf("WARNING: failed to delete request ID=%d: %v", reqID, err)
				} else {
					log.Printf("Deleted Seerr request ID=%d", reqID)
				}
			}
		}
	}

	message := fmt.Sprintf("%s deleted successfully.", intent.Title)

	log.Println(message)
	log.Println("────────────────────────────────────────")
	respondWithJSON(w, http.StatusOK, DeleteResponse{
		Message:   message,
		Title:     intent.Title,
		MediaType: intent.MediaType,
		SeerrID:   seerrMediaID,
	})
}

// latestRequest is the most recent Seerr request, as needed by "delete last request".
type latestRequest struct {
	RequestID   int
	Title       string
	MediaType   string
	MediaID     int // Seerr's own media ID
	MediaStatus int
	TmdbID      int
	Seasons     []int // seasons in this request (tv only)
	ServiceID   int   // Sonarr/Radarr server ID in Seerr's settings
	ExternalID  int   // series/movie ID in Sonarr/Radarr (0 until pushed)
}

// seasonDeleteTarget is a TV show plus the seasons to remove from it.
type seasonDeleteTarget struct {
	Title       string
	MediaID     int // Seerr's own media ID
	MediaStatus int
	TmdbID      int
	Seasons     []int
	ServiceID   int   // Sonarr server in Seerr's settings
	ExternalID  int   // series ID in Sonarr (0 until pushed)
	RequestIDs  []int // Seerr requests to delete (only ones fully within Seasons)
}

// seasonsInUse splits the show's requested/available seasons into the ones being
// deleted and the others, which a season delete must leave alone. It also returns
// the show's Seerr requests (request ID → seasons).
//
// Seerr's per-season status only changes once episodes arrive, so a season that is
// requested but still downloading shows as "unknown" there — the requests are what
// reveal it.
func seasonsInUse(tmdbID, seerrMediaID int, target []int) (targeted, others []int, requests map[int][]int, err error) {
	show, err := fetchTVDetail(tmdbID)
	if err != nil {
		return nil, nil, nil, err
	}
	requests, err = seerrRequestSeasons(seerrMediaID)
	if err != nil {
		return nil, nil, nil, err
	}

	inUse := map[int]bool{}
	for n := range show.seasonStatuses() {
		inUse[n] = true
	}
	for _, rs := range requests {
		for _, n := range rs {
			inUse[n] = true
		}
	}

	want := map[int]bool{}
	for _, n := range target {
		want[n] = true
	}
	for n := range inUse {
		if want[n] {
			targeted = append(targeted, n)
		} else {
			others = append(others, n)
		}
	}
	sort.Ints(targeted)
	sort.Ints(others)
	return targeted, others, requests, nil
}

// executeSeasonDelete removes only the target seasons: unmonitors them in Sonarr,
// drops their queued downloads and episode files, then deletes the Seerr requests
// that only covered those seasons. Seerr's API can only delete a whole series, so
// this talks to Sonarr directly, using the address and API key from Seerr's own
// Sonarr settings.
func executeSeasonDelete(w http.ResponseWriter, t seasonDeleteTarget) {
	seasonsLabel := formatSeasons(t.Seasons)
	var problems []string

	if t.ExternalID == 0 && t.MediaStatus >= 3 {
		// Pushed to Sonarr, but Seerr didn't say which series — stop before touching anything.
		log.Printf("ERROR season delete for %q: Seerr has no Sonarr series ID (status=%d)", t.Title, t.MediaStatus)
		log.Println("────────────────────────────────────────")
		respondWithError(w, fmt.Sprintf("Couldn't find %s in Sonarr, so nothing was deleted.", t.Title), http.StatusBadGateway)
		return
	}

	if t.ExternalID == 0 {
		log.Printf("Not yet in Sonarr (status=%d), only removing the Seerr request", t.MediaStatus)
	} else if sonarr, err := sonarrForService(t.ServiceID); err != nil {
		problems = append(problems, fmt.Sprintf("Sonarr settings: %v", err))
	} else {
		if err := sonarr.removeSeasons(t.ExternalID, t.Seasons); err != nil {
			problems = append(problems, fmt.Sprintf("Sonarr: %v", err))
		}
	}

	for _, id := range t.RequestIDs {
		if err := deleteSeerrRequest(id); err != nil {
			problems = append(problems, fmt.Sprintf("Seerr request %d: %v", id, err))
		}
	}

	if len(problems) > 0 {
		log.Printf("ERROR season delete for %q %s: %s", t.Title, seasonsLabel, strings.Join(problems, "; "))
		log.Println("────────────────────────────────────────")
		respondWithError(w, fmt.Sprintf("Couldn't fully delete %s %s — check the logs.", t.Title, seasonsLabel), http.StatusBadGateway)
		return
	}

	message := fmt.Sprintf("Deleted %s of %s.", seasonsLabel, t.Title)
	log.Println(message)
	log.Println("────────────────────────────────────────")
	respondWithJSON(w, http.StatusOK, DeleteResponse{
		Message:   message,
		Title:     t.Title,
		MediaType: "tv",
		SeerrID:   t.MediaID,
	})
}

// seerrRequestSeasons lists the Seerr requests for a media entry with their seasons.
func seerrRequestSeasons(seerrMediaID int) (map[int][]int, error) {
	listURL := fmt.Sprintf("%s/api/v1/request?take=1000&sort=added&filter=all", cfg.SeerrURL)
	req, _ := http.NewRequest(http.MethodGet, listURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Seerr request list returned status %d", resp.StatusCode)
	}

	var result struct {
		Results []struct {
			ID    int `json:"id"`
			Media struct {
				ID int `json:"id"`
			} `json:"media"`
			Seasons []struct {
				SeasonNumber int `json:"seasonNumber"`
			} `json:"seasons"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode requests: %w", err)
	}
	out := map[int][]int{}
	for _, r := range result.Results {
		if r.Media.ID != seerrMediaID {
			continue
		}
		out[r.ID] = []int{}
		for _, s := range r.Seasons {
			out[r.ID] = append(out[r.ID], s.SeasonNumber)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Sonarr (direct) — only for deleting individual seasons
// ---------------------------------------------------------------------------

type sonarrClient struct {
	baseURL string
	apiKey  string
}

// sonarrForService reads Sonarr's address and API key from Seerr's settings,
// picking the server Seerr used for this media (or the default non-4K one).
func sonarrForService(serviceID int) (*sonarrClient, error) {
	req, _ := http.NewRequest(http.MethodGet, cfg.SeerrURL+"/api/v1/settings/sonarr", nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Seerr returned status %d", resp.StatusCode)
	}

	var servers []struct {
		ID        int    `json:"id"`
		Hostname  string `json:"hostname"`
		Port      int    `json:"port"`
		APIKey    string `json:"apiKey"`
		UseSSL    bool   `json:"useSsl"`
		BaseURL   string `json:"baseUrl"`
		Is4k      bool   `json:"is4k"`
		IsDefault bool   `json:"isDefault"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&servers); err != nil {
		return nil, fmt.Errorf("failed to decode Sonarr settings: %w", err)
	}

	pick := -1
	for i, s := range servers {
		if s.ID == serviceID {
			pick = i
			break
		}
		if pick == -1 && s.IsDefault && !s.Is4k {
			pick = i
		}
	}
	if pick == -1 && len(servers) > 0 {
		pick = 0
	}
	if pick == -1 {
		return nil, errors.New("no Sonarr server configured in Seerr")
	}

	s := servers[pick]
	scheme := "http"
	if s.UseSSL {
		scheme = "https"
	}
	base := fmt.Sprintf("%s://%s:%d%s", scheme, s.Hostname, s.Port, strings.TrimSuffix(s.BaseURL, "/"))
	debugf("Using Sonarr at %s", base)
	return &sonarrClient{baseURL: base, apiKey: s.APIKey}, nil
}

func (c *sonarrClient) do(method, path string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.baseURL+path, rdr)
	req.Header.Set("X-Api-Key", c.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("%s %s returned status %d", method, path, resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// removeSeasons unmonitors the given seasons (so nothing new is grabbed), removes
// their queued downloads and deletes their episode files.
func (c *sonarrClient) removeSeasons(seriesID int, seasons []int) error {
	want := map[int]bool{}
	for _, n := range seasons {
		want[n] = true
	}

	// 1. Unmonitor. The series is sent back as-is, with only the season flags changed,
	// so no other field gets reset.
	var series map[string]any
	if err := c.do(http.MethodGet, fmt.Sprintf("/api/v3/series/%d", seriesID), nil, &series); err != nil {
		return err
	}
	if list, ok := series["seasons"].([]any); ok {
		for _, item := range list {
			if season, ok := item.(map[string]any); ok {
				if n, ok := season["seasonNumber"].(float64); ok && want[int(n)] {
					season["monitored"] = false
				}
			}
		}
	}
	if err := c.do(http.MethodPut, fmt.Sprintf("/api/v3/series/%d", seriesID), series, nil); err != nil {
		return err
	}
	log.Printf("Sonarr: unmonitored %s of series %d", formatSeasons(seasons), seriesID)

	// 2. Drop queued/in-progress downloads for those seasons. A season pack is one
	// download listed once per episode; removing it once removes every entry, so
	// each download is removed only once.
	var queue []struct {
		ID           int    `json:"id"`
		DownloadID   string `json:"downloadId"`
		SeasonNumber int    `json:"seasonNumber"`
		Episode      *struct {
			SeasonNumber int `json:"seasonNumber"`
		} `json:"episode"`
	}
	if err := c.do(http.MethodGet, fmt.Sprintf("/api/v3/queue/details?seriesId=%d&includeEpisode=true", seriesID), nil, &queue); err != nil {
		log.Printf("WARNING: Sonarr queue lookup failed: %v", err)
	}
	removedDownloads := map[string]bool{}
	for _, q := range queue {
		n := q.SeasonNumber
		if q.Episode != nil {
			n = q.Episode.SeasonNumber
		}
		if !want[n] || (q.DownloadID != "" && removedDownloads[q.DownloadID]) {
			continue
		}
		err := c.do(http.MethodDelete, fmt.Sprintf("/api/v3/queue/%d?removeFromClient=true&blocklist=false", q.ID), nil, nil)
		if err != nil && !strings.Contains(err.Error(), "status 404") {
			log.Printf("WARNING: removing queue item %d failed: %v", q.ID, err)
			continue
		}
		removedDownloads[q.DownloadID] = true
		log.Printf("Sonarr: removed queued download %d (season %d)", q.ID, n)
	}

	// 3. Delete episode files of those seasons.
	var files []struct {
		ID           int `json:"id"`
		SeasonNumber int `json:"seasonNumber"`
	}
	if err := c.do(http.MethodGet, fmt.Sprintf("/api/v3/episodefile?seriesId=%d", seriesID), nil, &files); err != nil {
		return err
	}
	deleted := 0
	for _, f := range files {
		if !want[f.SeasonNumber] {
			continue
		}
		if err := c.do(http.MethodDelete, fmt.Sprintf("/api/v3/episodefile/%d", f.ID), nil, nil); err != nil {
			return err
		}
		deleted++
	}
	log.Printf("Sonarr: deleted %d episode file(s) from %s", deleted, formatSeasons(seasons))
	return nil
}

// fetchLatestSeerrRequest returns the most recent Seerr request.
// Used by "delete last request" to skip the LLM entirely.
func fetchLatestSeerrRequest() (latestRequest, error) {
	reqURL := fmt.Sprintf("%s/api/v1/request?take=1&sort=added&sortDirection=desc&filter=all", cfg.SeerrURL)
	if cfg.SeerrLastRequestDeleteUserID > 0 {
		reqURL += fmt.Sprintf("&requestedBy=%d", cfg.SeerrLastRequestDeleteUserID)
	}
	req, _ := http.NewRequest(http.MethodGet, reqURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))

	resp, err := httpClient.Do(req)
	if err != nil {
		return latestRequest{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return latestRequest{}, fmt.Errorf("Seerr request list returned status %d", resp.StatusCode)
	}

	var result struct {
		PageInfo struct {
			Results int `json:"results"`
		} `json:"pageInfo"`
		Results []struct {
			ID    int `json:"id"`
			Media struct {
				ID                int    `json:"id"`
				MediaType         string `json:"mediaType"`
				TmdbID            int    `json:"tmdbId"`
				Status            int    `json:"status"`
				ServiceID         int    `json:"serviceId"`
				ExternalServiceID int    `json:"externalServiceId"`
			} `json:"media"`
			Seasons []struct {
				SeasonNumber int `json:"seasonNumber"`
			} `json:"seasons"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return latestRequest{}, fmt.Errorf("failed to decode requests: %w", err)
	}

	log.Printf("Seerr request list: total=%d returned=%d", result.PageInfo.Results, len(result.Results))

	if len(result.Results) == 0 {
		return latestRequest{}, fmt.Errorf("no requests found in Seerr (total=%d)", result.PageInfo.Results)
	}

	latest := result.Results[0]
	lr := latestRequest{
		RequestID:   latest.ID,
		MediaType:   latest.Media.MediaType,
		MediaID:     latest.Media.ID,
		MediaStatus: latest.Media.Status,
		TmdbID:      latest.Media.TmdbID,
		ServiceID:   latest.Media.ServiceID,
		ExternalID:  latest.Media.ExternalServiceID,
	}
	for _, s := range latest.Seasons {
		lr.Seasons = append(lr.Seasons, s.SeasonNumber)
	}

	// Look up the human-readable title from Seerr's movie/tv detail endpoint.
	title, err := fetchMediaTitle(lr.TmdbID, lr.MediaType)
	if err != nil {
		log.Printf("WARNING: could not fetch title for tmdbID=%d: %v", lr.TmdbID, err)
		title = "Unknown"
	}
	lr.Title = title

	return lr, nil
}

// fetchMediaTitle looks up the human-readable title for a TMDB ID via Seerr.
func fetchMediaTitle(tmdbID int, mediaType string) (string, error) {
	var detailURL string
	if mediaType == "movie" {
		detailURL = fmt.Sprintf("%s/api/v1/movie/%d", cfg.SeerrURL, tmdbID)
	} else {
		detailURL = fmt.Sprintf("%s/api/v1/tv/%d", cfg.SeerrURL, tmdbID)
	}

	req, _ := http.NewRequest(http.MethodGet, detailURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Seerr returned status %d", resp.StatusCode)
	}

	// Movies use "title", TV shows use "name".
	var detail struct {
		Title string `json:"title"`
		Name  string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		return "", err
	}

	if detail.Title != "" {
		return detail.Title, nil
	}
	if detail.Name != "" {
		return detail.Name, nil
	}
	return "Unknown", nil
}

// removeFromArr deletes media files from Sonarr/Radarr via Seerr.
// Returns nil on success or if files were already gone (404).
func removeFromArr(mediaID int, mediaType string) error {
	deleteURL := fmt.Sprintf("%s/api/v1/media/%d/file", cfg.SeerrURL, mediaID)

	req, _ := http.NewRequest(http.MethodDelete, deleteURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))
	req.Header.Set("Content-Type", "application/json")

	log.Printf("Removing from %s: media ID=%d", arrName(mediaType), mediaID)

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		log.Printf("Files already gone from %s", arrName(mediaType))
		return nil
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("Seerr returned status %d", resp.StatusCode)
	}
	return nil
}

// clearSeerrMedia removes the Seerr entry and all associated requests ("Clear Data").
func clearSeerrMedia(seerrMediaID int) error {
	deleteURL := fmt.Sprintf("%s/api/v1/media/%d", cfg.SeerrURL, seerrMediaID)

	req, _ := http.NewRequest(http.MethodDelete, deleteURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("Seerr clear returned status %d", resp.StatusCode)
	}
	return nil
}

// findRequestIDsForMedia returns all Seerr request IDs belonging to a media entry.
func findRequestIDsForMedia(seerrMediaID int) ([]int, error) {
	searchURL := fmt.Sprintf("%s/api/v1/request?take=100&sort=added&filter=all", cfg.SeerrURL)
	req, _ := http.NewRequest(http.MethodGet, searchURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))

	log.Printf("Looking up requests for Seerr media ID=%d", seerrMediaID)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var result struct {
		Results []struct {
			ID    int `json:"id"`
			Media struct {
				ID int `json:"id"`
			} `json:"media"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode requests: %w", err)
	}

	var ids []int
	for _, r := range result.Results {
		if r.Media.ID == seerrMediaID {
			ids = append(ids, r.ID)
		}
	}
	log.Printf("Found %d request(s) for media ID=%d: %v", len(ids), seerrMediaID, ids)
	return ids, nil
}

// deleteSeerrRequest removes a single request entry from Seerr by ID.
func deleteSeerrRequest(requestID int) error {
	deleteURL := fmt.Sprintf("%s/api/v1/request/%d", cfg.SeerrURL, requestID)
	req, _ := http.NewRequest(http.MethodDelete, deleteURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))

	log.Printf("Deleting Seerr request ID=%d", requestID)

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("Seerr returned status %d", resp.StatusCode)
	}
	return nil
}

// arrName returns "Sonarr" or "Radarr" based on media type.
func arrName(mediaType string) string {
	if mediaType == "tv" {
		return "Sonarr"
	}
	return "Radarr"
}

// ---------------------------------------------------------------------------
// LLM – system prompt
// ---------------------------------------------------------------------------

func baseSystemPrompt(currentYear int) string {
	return fmt.Sprintf(`Extract media info from the prompt into JSON. Current year: %d. Return JSON only.

Examples:
- "The second and third season of Lost" → {"title":"Lost","mediaType":"tv","seasons":[2,3]}
- "Breaking Bad season 2" → {"title":"Breaking Bad","mediaType":"tv","seasons":[2]}
- "All seasons of Friends" → {"title":"Friends","mediaType":"tv","seasons":"all"}
- "Toy story five" → {"title":"Toy Story 5","mediaType":"movie"}
- "The batman movie from 2022" → {"title":"The Batman","mediaType":"movie","year":2022}
- "Avengers" → {"title":"The Avengers","mediaType":"movie"}
- "Avengers from 2012" → {"title":"The Avengers","mediaType":"movie","year":2012}
- "Obsession from this year" → {"title":"Obsession","mediaType":"movie","year":%d}
- "Digger with Tom Cruise" → {"title":"Digger","mediaType":"movie","actor":"Tom Cruise"}
- "The office with Steve Carell" → {"title":"The Office","mediaType":"tv","actor":"Steve Carell"}
- "Fargo show" → {"title":"Fargo","mediaType":"tv"}
- "Fargo the tv show" → {"title":"Fargo","mediaType":"tv"}
- "Fargo series" → {"title":"Fargo","mediaType":"tv"}
- "Fargo movie" → {"title":"Fargo","mediaType":"movie"}
- "The Truman Show" → {"title":"The Truman Show","mediaType":"movie"}

"movie", "film", "show", "tv show" and "series" said around a title tell the type; drop them from the title. Keep them only when they are part of the real title (The Truman Show is a movie).

JSON only. Clean title. No filler words.`, currentYear, currentYear)
}

// ---------------------------------------------------------------------------
// LLM – Gemini
// ---------------------------------------------------------------------------

func fetchSeerrUsername(userID int) string {
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/v1/user/%d", cfg.SeerrURL, userID), nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))
	resp, err := httpClientShort.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		return ""
	}
	defer resp.Body.Close()
	var u struct {
		Username     string `json:"username"`
		PlexUsername string `json:"plexUsername"`
		Email        string `json:"email"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&u); err != nil {
		return ""
	}
	if u.PlexUsername != "" {
		return u.PlexUsername
	}
	if u.Username != "" {
		return u.Username
	}
	return u.Email
}

func verifyGeminiModel(apiKey, modelName string) {
	url := "https://generativelanguage.googleapis.com/v1beta/models/" + modelName
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("x-goog-api-key", apiKey)

	resp, err := httpClientShort.Do(req)
	if err != nil {
		log.Printf("LLM model check failed (no network?): %v", err)
		return
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		log.Printf("LLM model confirmed available: %s", modelName)
	case http.StatusNotFound:
		log.Printf("WARNING: LLM model %q not found in your account — API may fall back to a different model", modelName)
	default:
		log.Printf("LLM model check returned status %d for %q", resp.StatusCode, modelName)
	}
}

// extractMediaIntent makes at most two Gemini calls.
//
// With a fallback model, the second call goes there: right away if the primary times out,
// is overloaded (503) or rate-limited (429), or after fallbackDelay if it just hasn't
// answered yet. The primary keeps running and the first usable answer wins, so a slow
// primary still gets through when the fallback is slower or down. The fallback has separate
// capacity and its own free-tier quota, and starting it early leaves it room inside Siri's
// ~11s window.
//
// Without a fallback, a timeout or 503 retries the primary once; a 429 is returned as-is
// since retrying can't succeed.
func extractMediaIntent(ctx context.Context, prompt string) (MediaIntent, error) {
	if cfg.LLMFallbackModel != "" {
		return extractMediaIntentWithFallback(ctx, prompt)
	}

	intent, err := extractMediaIntentOnce(ctx, cfg.LLMModel, prompt, geminiTimeout)
	if err == nil || ctx.Err() != nil {
		return intent, err
	}
	reason := geminiFailureReason(err)
	if reason == "" || isGeminiRateLimit(err) {
		return intent, err
	}
	log.Printf("%s %s, retrying once in 2s", cfg.LLMModel, reason)
	select {
	case <-time.After(2 * time.Second):
	case <-ctx.Done():
		return intent, ctx.Err()
	}
	return extractMediaIntentOnce(ctx, cfg.LLMModel, prompt, geminiTimeout)
}

func extractMediaIntentWithFallback(ctx context.Context, prompt string) (MediaIntent, error) {
	// Returning cancels whichever call is still running.
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		intent MediaIntent
		err    error
	}
	// Buffered, so the losing call can finish after we've returned.
	start := func(model string) <-chan result {
		ch := make(chan result, 1)
		go func() {
			intent, err := extractMediaIntentOnce(callCtx, model, prompt, geminiTimeout)
			ch <- result{intent, err}
		}()
		return ch
	}

	primary := start(cfg.LLMModel)
	var fallback <-chan result // nil (never ready) until the fallback is started
	var fallbackErr error
	timer := time.NewTimer(fallbackDelay)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return MediaIntent{}, ctx.Err()

		case <-timer.C:
			if fallback == nil {
				log.Printf("%s is slow, also asking %s", cfg.LLMModel, cfg.LLMFallbackModel)
				fallback = start(cfg.LLMFallbackModel)
			}

		case r := <-primary:
			reason := ""
			if r.err != nil {
				reason = geminiFailureReason(r.err)
			}
			// An answer, or an error another model wouldn't fix.
			if reason == "" {
				return r.intent, r.err
			}
			if fallbackErr != nil {
				return MediaIntent{}, fallbackErr
			}
			primary = nil
			if fallback == nil {
				log.Printf("%s %s, falling back to %s", cfg.LLMModel, reason, cfg.LLMFallbackModel)
				fallback = start(cfg.LLMFallbackModel)
			} else {
				log.Printf("%s %s, waiting for %s", cfg.LLMModel, reason, cfg.LLMFallbackModel)
			}

		case r := <-fallback:
			if r.err == nil || primary == nil {
				return r.intent, r.err
			}
			log.Printf("%s failed (%v), still waiting for %s", cfg.LLMFallbackModel, r.err, cfg.LLMModel)
			fallbackErr = r.err
		}
	}
}

// geminiFailureReason describes errors that another attempt or model may get past,
// and returns "" for all others.
func geminiFailureReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, errGeminiUnavailable):
		return "unavailable (503)"
	case isGeminiRateLimit(err):
		return "rate-limited (429)"
	}
	return ""
}

func isGeminiRateLimit(err error) bool {
	return strings.Contains(err.Error(), "429") || strings.Contains(err.Error(), "quota")
}

const (
	geminiTimeout = 15 * time.Second
	fallbackDelay = 3 * time.Second // a healthy model answers in ~1s
)

// thinkingConfigFor picks the lowest thinking level for models that otherwise think at
// "medium" or "high", which wastes Siri's ~11s window on a simple extraction. Levels differ
// per model and an unsupported one may be rejected, so models are listed by name
// (https://aistudio.google.com/docs/thinking); all others keep their default.
func thinkingConfigFor(modelName string) *genai.ThinkingConfig {
	switch modelName {
	case "gemini-3.6-flash", "gemini-3-flash-preview":
		return &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal}
	case "gemini-3.8-flash":
		return &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelLow}
	}
	return nil
}

func extractMediaIntentOnce(ctx context.Context, modelName, prompt string, timeout time.Duration) (MediaIntent, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resp, err := geminiClient.Models.GenerateContent(ctx, modelName, genai.Text(prompt), &genai.GenerateContentConfig{
		Temperature:       genai.Ptr[float32](0),
		SystemInstruction: &genai.Content{Parts: []*genai.Part{{Text: systemPrompt}}},
		ThinkingConfig:    thinkingConfigFor(modelName),
	})
	if err != nil {
		var apiErr genai.APIError
		if errors.As(err, &apiErr) {
			switch apiErr.Code {
			case http.StatusServiceUnavailable:
				return MediaIntent{}, errGeminiUnavailable
			case http.StatusGatewayTimeout:
				// The SDK passes our timeout on to Google (X-Server-Timeout), so a slow call
				// can end in Google's 504 before our own deadline fires. Same thing: a timeout.
				return MediaIntent{}, fmt.Errorf("%w (Gemini 504: %s)", context.DeadlineExceeded, apiErr.Message)
			}
		}
		return MediaIntent{}, err
	}

	if len(resp.Candidates) == 0 || resp.Candidates[0].Content == nil || len(resp.Candidates[0].Content.Parts) == 0 {
		return MediaIntent{}, fmt.Errorf("empty response from Gemini")
	}

	if c := resp.Candidates[0]; c.FinishReason != genai.FinishReasonStop {
		var ratings []string
		for _, r := range c.SafetyRatings {
			ratings = append(ratings, fmt.Sprintf("%s=%s", r.Category, r.Probability))
		}
		log.Printf("Gemini finish reason: %s, safety ratings: %v", c.FinishReason, ratings)
		if c.FinishReason == genai.FinishReasonSafety {
			return MediaIntent{}, fmt.Errorf("answer blocked by Gemini's safety filter")
		}
	}

	// Newer models can split one answer across several parts, e.g.
	// `{"title":"Girls","mediaType":"tv","se` + `asons":[3]}` — join them all.
	var sb strings.Builder
	for _, part := range resp.Candidates[0].Content.Parts {
		if !part.Thought {
			sb.WriteString(part.Text)
		}
	}
	raw := sb.String()

	// Strip markdown fencing for both logging and parsing.
	clean := strings.TrimPrefix(raw, "```json\n")
	clean = strings.TrimPrefix(clean, "```json")
	clean = strings.TrimPrefix(clean, "```\n")
	clean = strings.TrimPrefix(clean, "```")
	clean = strings.TrimSuffix(clean, "\n```")
	clean = strings.TrimSuffix(clean, "```")
	clean = strings.TrimSpace(clean)
	log.Printf("Gemini output (%s): %s", modelName, clean)

	start := strings.Index(clean, "{")
	end := strings.LastIndex(clean, "}")
	if start == -1 || end == -1 || end <= start {
		return MediaIntent{}, fmt.Errorf("no JSON found in Gemini response")
	}

	return parseAndValidateIntent(clean[start : end+1])
}

func parseAndValidateIntent(raw string) (MediaIntent, error) {
	raw = strings.TrimSpace(raw)

	var intent MediaIntent
	if err := json.Unmarshal([]byte(raw), &intent); err != nil {
		return MediaIntent{}, fmt.Errorf("invalid JSON from LLM: %w", err)
	}

	if intent.Title == "" || intent.MediaType == "" {
		return MediaIntent{}, fmt.Errorf("response missing required fields: title and mediaType")
	}
	if intent.MediaType != "movie" && intent.MediaType != "tv" {
		return MediaIntent{}, fmt.Errorf("invalid mediaType %q: must be 'movie' or 'tv'", intent.MediaType)
	}

	if intent.MediaType == "tv" {
		switch v := intent.Seasons.(type) {
		case string:
			if v != "all" {
				intent.Seasons = nil
			}
		case []any, nil:
			// valid — JSON always unmarshals arrays as []any, never []int
		case float64:
			// Gemini occasionally returns a scalar instead of a one-element array
			intent.Seasons = []any{v}
		default:
			intent.Seasons = nil
		}
	} else {
		intent.Seasons = nil
	}

	return intent, nil
}

// ---------------------------------------------------------------------------
// Seerr – search
// ---------------------------------------------------------------------------

func searchSeerr(title string) ([]SeerrSearchResult, error) {
	encoded := strings.ReplaceAll(url.QueryEscape(title), "+", "%20")
	searchURL := fmt.Sprintf("%s/api/v1/search?query=%s", cfg.SeerrURL, encoded)

	req, _ := http.NewRequest(http.MethodGet, searchURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))

	debugf("Searching Seerr for: %s", title)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var apiResponse struct {
		Results []SeerrSearchResult `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&apiResponse); err != nil {
		return nil, fmt.Errorf("failed to decode search response: %w", err)
	}

	return apiResponse.Results, nil
}

// findPerson returns the first person result for name, or nil if there is none.
func findPerson(name string) (*SeerrSearchResult, error) {
	results, err := searchSeerr(name)
	if err != nil {
		return nil, err
	}
	for i := range results {
		if results[i].MediaType == "person" {
			return &results[i], nil
		}
	}
	return nil, nil
}

// fetchPersonCredits returns the movies and shows a person acted in.
func fetchPersonCredits(personID int) ([]SeerrSearchResult, error) {
	creditsURL := fmt.Sprintf("%s/api/v1/person/%d/combined_credits", cfg.SeerrURL, personID)

	req, _ := http.NewRequest(http.MethodGet, creditsURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Seerr person credits returned status %d", resp.StatusCode)
	}

	var credits struct {
		Cast []SeerrSearchResult `json:"cast"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&credits); err != nil {
		return nil, fmt.Errorf("failed to decode person credits: %w", err)
	}

	debugf("Fetched person credits: id=%d cast=%d", personID, len(credits.Cast))
	return credits.Cast, nil
}

// ---------------------------------------------------------------------------
// Seerr – TV detail
// ---------------------------------------------------------------------------

// tvDetail is Seerr's /tv/{id} response. The search endpoint's mediaInfo has no
// per-season information, so anything that depends on seasons needs this.
type tvDetail struct {
	TotalSeasons int `json:"numberOfSeasons"`
	Seasons      []struct {
		SeasonNumber int `json:"seasonNumber"`
		EpisodeCount int `json:"episodeCount"`
	} `json:"seasons"`
	MediaInfo *MediaInfo `json:"mediaInfo,omitempty"`
}

// seasonStatuses maps each season that is requested or available to its status
// (2 = pending, 3 = requested, 4 = partially available, 5 = available). Seasons
// that can still be requested are absent.
//
// Seerr's per-season status only changes once episodes arrive; until then a
// requested season only shows up in the requests. Which requests and statuses
// count follows Seerr's own duplicate check.
func (d tvDetail) seasonStatuses() map[int]int {
	out := map[int]int{}
	if d.MediaInfo == nil {
		return out
	}
	for _, r := range d.MediaInfo.Requests {
		if r.Is4k || r.Status == 3 || r.Status == 5 {
			continue
		}
		status := 3
		if r.Status == 1 {
			status = 2
		}
		for _, s := range r.Seasons {
			out[s.SeasonNumber] = max(out[s.SeasonNumber], status)
		}
	}
	for _, s := range d.MediaInfo.Seasons {
		// 1 = unknown, 7 = deleted
		if s.Status != 1 && s.Status != 7 {
			out[s.SeasonNumber] = max(out[s.SeasonNumber], s.Status)
		}
	}
	return out
}

func fetchTVDetail(tvID int) (tvDetail, error) {
	detailURL := fmt.Sprintf("%s/api/v1/tv/%d", cfg.SeerrURL, tvID)

	req, _ := http.NewRequest(http.MethodGet, detailURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))

	resp, err := httpClient.Do(req)
	if err != nil {
		return tvDetail{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return tvDetail{}, fmt.Errorf("Seerr TV detail returned status %d", resp.StatusCode)
	}

	var detail tvDetail
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		return tvDetail{}, fmt.Errorf("failed to decode TV detail: %w", err)
	}

	debugf("Fetched TV detail: id=%d totalSeasons=%d requested/available=%v", tvID, detail.TotalSeasons, detail.seasonStatuses())
	return detail, nil
}

// ---------------------------------------------------------------------------
// Seerr – request
// ---------------------------------------------------------------------------

func requestMedia(intent MediaIntent, mediaID int) (int, error) {
	profileID := defaultProfile(intent.MediaType)

	payload := RequestPayload{
		MediaType: intent.MediaType,
		MediaID:   mediaID,
		ProfileID: profileID,
	}

	if intent.MediaType == "tv" {
		switch v := intent.Seasons.(type) {
		case string:
			if v == "all" {
				payload.Seasons = "all"
			} else {
				payload.Seasons = []int{1}
			}
		case []any:
			var nums []int
			for _, item := range v {
				if f, ok := item.(float64); ok {
					nums = append(nums, int(f))
				}
			}
			if len(nums) > 0 {
				payload.Seasons = nums
			} else {
				payload.Seasons = []int{1}
			}
		case []int:
			// Reached when TV season override sets []int directly.
			if len(v) > 0 {
				payload.Seasons = v
			} else {
				payload.Seasons = []int{1}
			}
		default:
			payload.Seasons = []int{1}
		}
	}

	if intent.MediaType == "tv" {
		log.Printf("Requesting: %s [%s] seasons=%v", intent.Title, intent.MediaType, payload.Seasons)
	} else {
		log.Printf("Requesting: %s [%s]", intent.Title, intent.MediaType)
	}

	jsonBytes, _ := json.Marshal(payload)
	debugf("Request payload: %s", jsonBytes)

	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/v1/request", cfg.SeerrURL), bytes.NewBuffer(jsonBytes))
	req.Header.Set("X-Api-Key", cfg.SeerrAPIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return profileID, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		debugf("Seerr error response: %s", body)
		return profileID, fmt.Errorf("Seerr returned status %d", resp.StatusCode)
	}
	return profileID, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// handleLogsRaw serves the raw log buffer as plain text for JS polling.
// GET /logs/raw
func handleLogsRaw(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondWithError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, logsBuf.String())
}

// handleLogs serves recent logs as a styled HTML page with live JS polling.
// Scroll position is preserved between updates; auto-scroll only fires when
// already at the bottom.
// GET /logs
func handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondWithError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, `<!DOCTYPE html>
<html><head>
<title>Seerri logs</title>
<link rel="icon" type="image/png" sizes="32x32" href="/seerri.png">
<link rel="apple-touch-icon" href="/seerri.png">
<style>
body { background: #0d1117; color: #c9d1d9; font-family: monospace; font-size: 13px; padding: 20px; }
pre { white-space: pre-wrap; word-wrap: break-word; }
</style>
</head><body>
<pre id="log">%s</pre>
<script>
var pre = document.getElementById('log');
window.scrollTo(0, document.body.scrollHeight);
setInterval(function() {
	var atBottom = window.innerHeight + window.scrollY >= document.body.scrollHeight - 50;
	fetch('/logs/raw').then(function(r) { return r.text(); }).then(function(text) {
		pre.textContent = text;
		if (atBottom) window.scrollTo(0, document.body.scrollHeight);
	});
}, 10000);
</script>
</body></html>`, html.EscapeString(logsBuf.String()))
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func respondWithJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func respondWithError(w http.ResponseWriter, msg string, code int) {
	respondWithJSON(w, code, map[string]string{"message": msg})
}

func mustEnvInt(key string) int {
	val := os.Getenv(key)
	if val == "" {
		log.Fatalf("Missing required environment variable: %s", key)
	}
	i, err := strconv.Atoi(val)
	if err != nil {
		log.Fatalf("Invalid integer for %s: %s", key, val)
	}
	return i
}

func mustEnv(key string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	log.Fatalf("Missing required environment variable: %s", key)
	return ""
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v, ok := os.LookupEnv(key); ok {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return fallback
}

// formatSeasons is worded for Siri, which pauses at commas: "season 2",
// "seasons 2 and 3", "seasons 1 to 5", "seasons 1, 3 and 5".
func formatSeasons(seasons []int) string {
	sorted := slices.Compact(slices.Sorted(slices.Values(seasons)))
	if len(sorted) == 1 {
		return fmt.Sprintf("season %d", sorted[0])
	}
	var parts []string
	for i := 0; i < len(sorted); {
		end := i
		for end+1 < len(sorted) && sorted[end+1] == sorted[end]+1 {
			end++
		}
		if end-i >= 2 {
			parts = append(parts, fmt.Sprintf("%d to %d", sorted[i], sorted[end]))
			i = end + 1
		} else {
			parts = append(parts, strconv.Itoa(sorted[i]))
			i++
		}
	}
	if len(parts) == 1 {
		return "seasons " + parts[0]
	}
	last := len(parts) - 1
	return fmt.Sprintf("seasons %s and %s", strings.Join(parts[:last], ", "), parts[last])
}

func toIntSlice(v any) ([]int, bool) {
	switch s := v.(type) {
	case []int:
		return s, true
	case []any:
		var out []int
		for _, item := range s {
			if f, ok := item.(float64); ok {
				out = append(out, int(f))
			}
		}
		return out, len(out) > 0
	}
	return nil, false
}
