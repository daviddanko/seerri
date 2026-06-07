package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/generative-ai-go/genai"
	"google.golang.org/api/option"
)

// ---------------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------------

type Config struct {
	Port          string
	SeerrURL      string
	SeerrAPIKey   string
	LLMAPIKey     string
	RadarrProfile int
	SonarrProfile int
	LLMModel      string
}

var geminiClient *genai.Client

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
	return strings.Join(b.lines, "\n") + "\n"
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
}

type SeerrSearchResult struct {
	ID          int        `json:"id"`
	MediaType   string     `json:"mediaType"`
	ReleaseDate string     `json:"releaseDate"`
	MediaInfo   *MediaInfo `json:"mediaInfo,omitempty"`
}

type MediaInfo struct {
	ID      int            `json:"id"`
	Status  int            `json:"status"`
	Seasons []SeasonStatus `json:"seasons,omitempty"`
}

type SeasonStatus struct {
	SeasonNumber int `json:"seasonNumber"`
	Status       int `json:"status"`
}

type RequestPayload struct {
	MediaType string `json:"mediaType"`
	MediaID   int    `json:"mediaId"`
	ProfileID int    `json:"profileId"`
	TvdbID    int    `json:"tvdbId,omitempty"`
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
		for _, line := range strings.Split(string(data), "\n") {
			if line == "" {
				continue
			}
			if len(line) >= 19 {
				if t, err := time.Parse("2006/01/02 15:04:05", line[:19]); err == nil {
					if t.Before(cutoff) {
						continue
					}
				}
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
		Port:          getEnv("PORT", "4000"),
		SeerrURL:      mustEnv("SEERR_URL"),
		SeerrAPIKey:   mustEnv("SEERR_API_KEY"),
		LLMAPIKey:     llmAPIKey,
		RadarrProfile: mustEnvInt("RADARR_DEFAULT_PROFILE_ID"),
		SonarrProfile: mustEnvInt("SONARR_DEFAULT_PROFILE_ID"),
		LLMModel:      strings.TrimPrefix(getEnv("LLM_MODEL", "gemini-2.5-flash"), "models/"),
	}

	// Cache system prompt once — same for every request.
	systemPrompt = baseSystemPrompt(time.Now().Year())

	var err error
	geminiClient, err = genai.NewClient(context.Background(), option.WithAPIKey(cfg.LLMAPIKey))
	if err != nil {
		log.Fatalf("Failed to init Gemini client: %v", err)
	}

	logFile := initLogFile()
	log.SetOutput(io.MultiWriter(os.Stdout, logsBuf, logFile))

	log.Printf(`
  _____ ______ ______ _____  _____  _____
 / ____|  ____|  ____|  __ \|  __ \|_   _|
| (___ | |__  | |__  | |__) | |__) | | |
 \___ \|  __| |  __| |  _  /|  _  /  | |
 ____) | |____| |____| | \ \| | \ \ _| |_
|_____/|______|______|_|  \_\_|  \_\_____|
 
  Version:  1.0.0
  Port:     %s
  Model:    %s
  Seerr:    %s
  Radarr:   profile %d
  Sonarr:   profile %d
   
`, cfg.Port, cfg.LLMModel, cfg.SeerrURL, cfg.RadarrProfile, cfg.SonarrProfile)

	verifyGeminiModel(cfg.LLMAPIKey, cfg.LLMModel)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/request", handleRequest)
	mux.HandleFunc("/api/delete", handleDelete)
	mux.HandleFunc("/logs", handleLogs)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/icon.png", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "assets/icon.png")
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
}

// resolveMedia extracts intent via LLM, searches Seerr, and returns the best match.
// On failure it writes the error response and returns nil — callers should return immediately.
func resolveMedia(w http.ResponseWriter, prompt string) (MediaIntent, *SeerrSearchResult) {
	intent, err := extractMediaIntent(prompt)
	if err != nil {
		log.Printf("ERROR extractMediaIntent: %v", err)

		errMsg := "Failed to extract media intent."
		if strings.Contains(err.Error(), "429") || strings.Contains(err.Error(), "quota") {
			errMsg = "Gemini rate limit exceeded."
		}

		respondWithError(w, errMsg, http.StatusInternalServerError)
		return MediaIntent{}, nil
	}

	if intent.MediaType == "movie" {
		if intent.Year > 0 {
			log.Printf("Extracted: {Title:%s MediaType:%s Year:%d}", intent.Title, intent.MediaType, intent.Year)
		} else {
			log.Printf("Extracted: {Title:%s MediaType:%s}", intent.Title, intent.MediaType)
		}
	} else {
		log.Printf("Extracted: {Title:%s MediaType:%s Seasons:%v}", intent.Title, intent.MediaType, intent.Seasons)
	}

	searchResults, err := searchSeerr(intent.Title)
	if err != nil {
		log.Printf("ERROR searchSeerr: %v", err)
		respondWithError(w, "Failed to search Seerr", http.StatusInternalServerError)
		return MediaIntent{}, nil
	}
	if len(searchResults) == 0 {
		respondWithError(w, "Media not found", http.StatusNotFound)
		return MediaIntent{}, nil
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
				return intent, r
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
			return intent, latest
		}
	}

	// Default: first result matching the media type.
	for i := range searchResults {
		if searchResults[i].MediaType == intent.MediaType {
			return intent, &searchResults[i]
		}
	}

	respondWithError(w, "Sorry, I couldn't find that media.", http.StatusNotFound)
	return MediaIntent{}, nil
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
	}
	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil || reqBody.Prompt == "" {
		respondWithError(w, "Prompt is required", http.StatusBadRequest)
		return
	}

	log.Printf("Received prompt: %q", reqBody.Prompt)

	intent, matched := resolveMedia(w, reqBody.Prompt)
	if matched == nil {
		return
	}

	// Pad with spaces for whole-word matching.
	promptLower := " " + strings.ToLower(reqBody.Prompt) + " "

	// Override LLM for "last / latest / newest / current" TV season queries.
	if intent.MediaType == "tv" &&
		(strings.Contains(promptLower, " last ") ||
			strings.Contains(promptLower, " latest ") ||
			strings.Contains(promptLower, " newest ") ||
			strings.Contains(promptLower, " current ") ||
			strings.Contains(promptLower, " currently running ")) {

		totalSeasons, err := fetchTVSeasonCount(matched.ID)
		if err == nil && totalSeasons > 0 {
			if strings.Contains(promptLower, "second to last") && totalSeasons > 1 {
				intent.Seasons = []int{totalSeasons - 1}
				log.Printf("Override: second-to-last season → %d", totalSeasons-1)
			} else {
				intent.Seasons = []int{totalSeasons}
				log.Printf("Override: last season → %d", totalSeasons)
			}
		}
	}

	// Check existing status.
	if matched.MediaInfo != nil {
		status := matched.MediaInfo.Status
		if status != 1 && status != 4 {
			alreadyMsg := fmt.Sprintf("%s is already processing, available, or has been requested.", intent.Title)
			log.Println(alreadyMsg)
			respondWithJSON(w, http.StatusOK, RequestResponse{
				Message:   alreadyMsg,
				Title:     intent.Title,
				MediaType: intent.MediaType,
				SeerrID:   matched.ID,
			})
			return
		}

		if status == 4 && intent.MediaType == "tv" {
			if seasons, ok := toIntSlice(intent.Seasons); ok {
				availableSeasons := map[int]bool{}
				for _, s := range matched.MediaInfo.Seasons {
					if s.Status != 1 {
						availableSeasons[s.SeasonNumber] = true
					}
				}
				var missing []int
				for _, s := range seasons {
					if !availableSeasons[s] {
						missing = append(missing, s)
					}
				}
				if len(missing) == 0 {
					allAvailMsg := fmt.Sprintf("All requested seasons of %s are already available or processing.", intent.Title)
					log.Println(allAvailMsg)
					respondWithJSON(w, http.StatusOK, RequestResponse{
						Message:   allAvailMsg,
						Title:     intent.Title,
						MediaType: intent.MediaType,
						Seasons:   seasons,
						SeerrID:   matched.ID,
					})
					return
				}
				intent.Seasons = missing
			}
		}
	}

	profileID := defaultProfile(intent.MediaType)
	if err := requestMedia(intent, matched.ID); err != nil {
		log.Printf("ERROR requestMedia: %v", err)
		respondWithError(w, "Failed to request media", http.StatusInternalServerError)
		return
	}

	successMsg := fmt.Sprintf("%s requested successfully.", intent.Title)
	if intent.MediaType == "tv" && intent.Seasons != nil {
		if seasons, ok := toIntSlice(intent.Seasons); ok {
			successMsg = fmt.Sprintf("%s season %v requested successfully.", intent.Title, seasons)
		}
	}

	log.Println(successMsg)
	respondWithJSON(w, http.StatusOK, RequestResponse{
		Message:   successMsg,
		Title:     intent.Title,
		MediaType: intent.MediaType,
		Seasons:   intent.Seasons,
		ProfileID: profileID,
		SeerrID:   matched.ID,
	})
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
		log.Println("Delete last request: querying Seerr for most recent request")

		title, mediaType, seerrMediaID, mediaStatus, err := fetchLatestSeerrRequest()
		if err != nil {
			log.Printf("ERROR fetchLatestSeerrRequest: %v", err)
			respondWithError(w, "No recent request found in Seerr.", http.StatusNotFound)
			return
		}

		log.Printf("Latest request: title=%q mediaType=%s seerrMediaID=%d status=%d", title, mediaType, seerrMediaID, mediaStatus)

		intent := MediaIntent{Title: title, MediaType: mediaType}
		matched := &SeerrSearchResult{
			MediaInfo: &MediaInfo{
				ID:     seerrMediaID,
				Status: mediaStatus,
			},
		}

		executeDelete(w, intent, matched)
		return
	}

	// Normal delete flow — resolve via LLM.
	intent, matched := resolveMedia(w, reqBody.Prompt)
	if matched == nil {
		return
	}

	// The search result ID is the TMDB/TVDB ID; the media endpoint needs Seerr's own ID.
	if matched.MediaInfo == nil || matched.MediaInfo.ID == 0 {
		respondWithJSON(w, http.StatusNotFound, DeleteResponse{
			Message:   fmt.Sprintf("%s exists but has no active entry in Seerr — nothing to remove.", intent.Title),
			Title:     intent.Title,
			MediaType: intent.MediaType,
			SeerrID:   matched.ID,
		})
		return
	}

	executeDelete(w, intent, matched)
}

// executeDelete removes files from Sonarr/Radarr and cleans up the Seerr entry.
// Shared by both normal delete and "delete last request".
// Status 3/4: removes files first, then clears Seerr.
// Status 1/2: no files yet, skips straight to Seerr cleanup.
func executeDelete(w http.ResponseWriter, intent MediaIntent, matched *SeerrSearchResult) {
	seerrMediaID := matched.MediaInfo.ID
	log.Printf("Seerr internal media ID: %d", seerrMediaID)

	// Status 3=Available, 4=Partial → has files. Status 1/2/5 → no files to remove.
	hasFiles := matched.MediaInfo.Status == 3 || matched.MediaInfo.Status == 4

	var filesRemoved bool
	var fileRemoveErr error

	if hasFiles {
		// Step 1 – remove files from Sonarr/Radarr.
		// A 404 means files are already gone — still proceed to clean up Seerr.
		filesRemoved, fileRemoveErr = removeFromArr(seerrMediaID, intent.MediaType)
		if fileRemoveErr != nil {
			log.Printf("ERROR removeFromArr: %v — will still attempt Seerr cleanup", fileRemoveErr)
		} else if filesRemoved {
			log.Printf("Media ID=%d removed from %s successfully", seerrMediaID, arrName(intent.MediaType))
		}
	} else {
		log.Printf("Status=%d — no files to remove from %s, skipping file deletion", matched.MediaInfo.Status, arrName(intent.MediaType))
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
	} else {
		log.Printf("Seerr media entry %d cleared successfully", seerrMediaID)
	}

	// Build an accurate response message reflecting what actually happened.
	var message string
	switch {
	case filesRemoved:
		message = fmt.Sprintf("%s removed from %s successfully.", intent.Title, arrName(intent.MediaType))
	case !hasFiles:
		message = fmt.Sprintf("%s request deleted. No files were downloaded yet.", intent.Title)
	case fileRemoveErr == nil:
		message = fmt.Sprintf("%s — Seerr entry cleared. Files were already missing from %s.", intent.Title, arrName(intent.MediaType))
	default:
		message = fmt.Sprintf("%s — Seerr entry cleared, but file removal from %s failed.", intent.Title, arrName(intent.MediaType))
	}

	respondWithJSON(w, http.StatusOK, DeleteResponse{
		Message:   message,
		Title:     intent.Title,
		MediaType: intent.MediaType,
		SeerrID:   seerrMediaID,
	})
}

// fetchLatestSeerrRequest returns the most recent Seerr request (title, type, ID, status).
// Used by "delete last request" to skip the LLM entirely.
func fetchLatestSeerrRequest() (title string, mediaType string, seerrMediaID int, mediaStatus int, err error) {
	reqURL := fmt.Sprintf("%s/api/v1/request?take=1&sort=added&filter=all", cfg.SeerrURL)
	req, _ := http.NewRequest(http.MethodGet, reqURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))

	log.Println("Fetching latest request from Seerr")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", "", 0, 0, err
	}
	defer resp.Body.Close()

	var result struct {
		Results []struct {
			ID    int `json:"id"`
			Media struct {
				ID        int    `json:"id"`
				MediaType string `json:"mediaType"`
				TmdbID    int    `json:"tmdbId"`
				Status    int    `json:"status"`
			} `json:"media"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", "", 0, 0, fmt.Errorf("failed to decode requests: %w", err)
	}

	if len(result.Results) == 0 {
		return "", "", 0, 0, fmt.Errorf("no requests found in Seerr")
	}

	latest := result.Results[0]
	seerrMediaID = latest.Media.ID
	mediaType = latest.Media.MediaType
	mediaStatus = latest.Media.Status

	// Look up the human-readable title from Seerr's movie/tv detail endpoint.
	title, err = fetchMediaTitle(latest.Media.TmdbID, mediaType)
	if err != nil {
		log.Printf("WARNING: could not fetch title for tmdbID=%d: %v", latest.Media.TmdbID, err)
		title = "Unknown"
	}

	return title, mediaType, seerrMediaID, mediaStatus, nil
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
// Returns (true, nil) on success, (false, nil) if 404 (already gone), (false, err) otherwise.
func removeFromArr(mediaID int, mediaType string) (bool, error) {
	deleteURL := fmt.Sprintf("%s/api/v1/media/%d/file", cfg.SeerrURL, mediaID)

	req, _ := http.NewRequest(http.MethodDelete, deleteURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))
	req.Header.Set("Content-Type", "application/json")

	log.Printf("Removing media ID=%d from %s via %s", mediaID, arrName(mediaType), deleteURL)

	resp, err := httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	log.Printf("Seerr delete response status: %d", resp.StatusCode)

	if resp.StatusCode == http.StatusNotFound {
		log.Printf("Files not found in %s (already removed?) — will still clean up Seerr entry", arrName(mediaType))
		return false, nil
	}
	if resp.StatusCode >= 400 {
		return false, fmt.Errorf("Seerr returned status %d", resp.StatusCode)
	}
	return true, nil
}

// clearSeerrMedia removes the Seerr entry and all associated requests ("Clear Data").
func clearSeerrMedia(seerrMediaID int) error {
	deleteURL := fmt.Sprintf("%s/api/v1/media/%d", cfg.SeerrURL, seerrMediaID)

	req, _ := http.NewRequest(http.MethodDelete, deleteURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))

	log.Printf("Clearing Seerr media entry ID=%d", seerrMediaID)

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	log.Printf("Seerr clear response status: %d", resp.StatusCode)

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
	return fmt.Sprintf(`You're an assistant that extracts media request information from user prompts.

The current year is %d. If the user says "this year", "current year", or "from this year", use %d as the year.

Analyze the prompt and return a JSON object with the following structure:
{
  "title": "exact title of the movie/show",
  "mediaType": "movie" or "tv",
  "seasons": "all" or [1,2,3] (array of season numbers, only for TV shows),
}

Examples:
- "I want to watch Breaking Bad season 1" → {"title":"Breaking Bad","mediaType":"tv","seasons":[1]}
- "Add all seasons of Friends" → {"title":"Friends","mediaType":"tv","seasons":"all"}
- "Download Avengers" → {"title":"The Avengers","mediaType":"movie"}
- "The second Godfather movie" → search for all the Godfather movies and deduce which one is the last one {"title":"The Godfather Part 2","mediaType":"movie"}
- "Download the second to last season of The Big Bang Theory" → search for the The Big Bang Theory seasons and deduce which is the second to last one  {"title":"The Big Bang Theory","mediaType":"tv","seasons":[11]}
- "The primetime movie from 2026" → {"title":"Primetime","mediaType":"movie","year":2026}
- "The new Inception movie from 2010" → {"title":"Inception","mediaType":"movie","year":2010}
- "Download Avengers from 2012" → {"title":"The Avengers","mediaType":"movie","year":2012}
- "Obsession from this year" → {"title":"Obsession","mediaType":"movie","year":%d}

Important: ignore filler words and extract only the clean title. If the user mentions a specific year, include it as "year". If no year is mentioned, omit "year".

Respond with JSON only, no additional text or formatting.`, currentYear, currentYear, currentYear)
}

// ---------------------------------------------------------------------------
// LLM – Gemini
// ---------------------------------------------------------------------------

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

func extractMediaIntent(prompt string) (MediaIntent, error) {
	ctx := context.Background()

	model := geminiClient.GenerativeModel(cfg.LLMModel)
	model.SetTemperature(0)
	model.SystemInstruction = &genai.Content{
		Parts: []genai.Part{genai.Text(systemPrompt)},
	}

	resp, err := model.GenerateContent(ctx, genai.Text(prompt))
	if err != nil {
		return MediaIntent{}, err
	}

	if len(resp.Candidates) == 0 || len(resp.Candidates[0].Content.Parts) == 0 {
		return MediaIntent{}, fmt.Errorf("empty response from Gemini")
	}

	raw := fmt.Sprint(resp.Candidates[0].Content.Parts[0])
	log.Printf("Gemini raw output: %s", raw)

	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start == -1 || end == -1 || end <= start {
		return MediaIntent{}, fmt.Errorf("no JSON found in Gemini response")
	}

	return parseAndValidateIntent(raw[start : end+1])
}

func parseAndValidateIntent(raw string) (MediaIntent, error) {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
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

	log.Printf("Searching Seerr for: %s", title)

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

// ---------------------------------------------------------------------------
// Seerr – TV detail
// ---------------------------------------------------------------------------

func fetchTVSeasonCount(tvID int) (int, error) {
	detailURL := fmt.Sprintf("%s/api/v1/tv/%d", cfg.SeerrURL, tvID)

	req, _ := http.NewRequest(http.MethodGet, detailURL, nil)
	req.Header.Set("X-Api-Key", strings.TrimSpace(cfg.SeerrAPIKey))

	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("Seerr TV detail returned status %d", resp.StatusCode)
	}

	var detail struct {
		NumberOfSeasons int `json:"numberOfSeasons"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		return 0, fmt.Errorf("failed to decode TV detail: %w", err)
	}

	log.Printf("Fetched TV detail: id=%d totalSeasons=%d", tvID, detail.NumberOfSeasons)
	return detail.NumberOfSeasons, nil
}

// ---------------------------------------------------------------------------
// Seerr – request
// ---------------------------------------------------------------------------

func requestMedia(intent MediaIntent, mediaID int) error {
	profileID := defaultProfile(intent.MediaType)

	payload := RequestPayload{
		MediaType: intent.MediaType,
		MediaID:   mediaID,
		ProfileID: profileID,
	}

	if intent.MediaType == "tv" {
		payload.TvdbID = mediaID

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
	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/v1/request", cfg.SeerrURL), bytes.NewBuffer(jsonBytes))
	req.Header.Set("X-Api-Key", cfg.SeerrAPIKey)
	req.Header.Set("Content-Type", "application/json")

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

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// handleLogs serves recent application logs as a styled HTML page.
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
<link rel="icon" type="image/png" sizes="32x32" href="/icon.png">
<link rel="apple-touch-icon" href="/icon.png">
<style>
body { background: #0d1117; color: #c9d1d9; font-family: monospace; font-size: 13px; padding: 20px; }
pre { white-space: pre-wrap; word-wrap: break-word; }
</style>
</head><body>
<pre>%s</pre>
</body></html>`, logsBuf.String())
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS, DELETE")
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

func mustEnv(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	log.Fatalf("Missing required environment variable (tried: %s)", strings.Join(keys, ", "))
	return ""
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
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
