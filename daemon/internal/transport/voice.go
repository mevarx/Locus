package transport

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"
)

const maxVoiceUploadBytes = 10 * 1024 * 1024 // 10 MiB

func resolveSTTConfig() (baseURL, apiKey, model string) {
	baseURL = strings.TrimRight(strings.TrimSpace(os.Getenv("STT_BASE_URL")), "/")
	apiKey = strings.TrimSpace(os.Getenv("STT_API_KEY"))
	model = strings.TrimSpace(os.Getenv("STT_MODEL"))

	// Fall back to LLM_BASE_URL / LLM_API_KEY only if STT_BASE_URL is unset and LLM_API_KEY is present.
	if baseURL == "" && strings.TrimSpace(os.Getenv("LLM_API_KEY")) != "" {
		baseURL = strings.TrimRight(strings.TrimSpace(os.Getenv("LLM_BASE_URL")), "/")
		if baseURL == "" {
			baseURL = "https://api.openai.com/v1"
		}
		if apiKey == "" {
			apiKey = strings.TrimSpace(os.Getenv("LLM_API_KEY"))
		}
	}
	if model == "" {
		if strings.Contains(strings.ToLower(baseURL), "groq.com") {
			model = "whisper-large-v3-turbo"
		} else {
			model = "whisper-1"
		}
	}
	return baseURL, apiKey, model
}

func isLoopbackSTT(baseURL string) bool {
	low := strings.ToLower(baseURL)
	return strings.HasPrefix(low, "http://127.0.0.1") || strings.HasPrefix(low, "http://localhost") || strings.HasPrefix(low, "http://[::1]")
}

func (s *WSServer) handleVoiceStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, _, ok := s.resolveWebSession(r.Context(), r); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}
	baseURL, apiKey, model := resolveSTTConfig()
	configured := baseURL != "" && (apiKey != "" || isLoopbackSTT(baseURL))
	writeJSON(w, http.StatusOK, map[string]any{
		"api_configured": configured,
		"stt_base_url":   baseURL,
		"stt_model":      model,
	})
}

func (s *WSServer) handleVoiceTranscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != "" && !isSameOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	if _, _, ok := s.resolveWebSession(r.Context(), r); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}

	baseURL, apiKey, model := resolveSTTConfig()
	if baseURL == "" || (apiKey == "" && !isLoopbackSTT(baseURL)) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Whisper API not configured (set STT_BASE_URL + STT_API_KEY in locus.env, e.g. Groq Whisper or local whisper.cpp)",
		})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxVoiceUploadBytes)
	if err := r.ParseMultipartForm(maxVoiceUploadBytes); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid audio upload"})
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing 'file' audio field"})
		return
	}
	defer file.Close()

	audioBytes, err := io.ReadAll(io.LimitReader(file, maxVoiceUploadBytes))
	if err != nil || len(audioBytes) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "empty audio payload"})
		return
	}
	filename := "voice.webm"
	if header != nil && strings.TrimSpace(header.Filename) != "" {
		filename = header.Filename
	}

	var outBuf bytes.Buffer
	mw := multipart.NewWriter(&outBuf)
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "multipart build failed"})
		return
	}
	if _, err := part.Write(audioBytes); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "multipart write failed"})
		return
	}
	_ = mw.WriteField("model", model)
	_ = mw.Close()

	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, baseURL+"/audio/transcriptions", &outBuf)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "upstream request failed"})
		return
	}
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	if apiKey != "" {
		upReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	upResp, err := client.Do(upReq)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "transcription request failed"})
		return
	}
	defer upResp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(upResp.Body, 512*1024))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "failed to read transcription response"})
		return
	}
	if upResp.StatusCode >= 300 {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "transcription upstream error"})
		return
	}
	var parsed struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "malformed transcription response"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"text": strings.TrimSpace(parsed.Text),
	})
}
