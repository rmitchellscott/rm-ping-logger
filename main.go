package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

type lokiStream struct {
	Stream map[string]string `json:"stream"`
	Values [][]string        `json:"values"`
}

type lokiPush struct {
	Streams []lokiStream `json:"streams"`
}

func main() {
	lokiURL := os.Getenv("LOKI_URL")
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	marDir := os.Getenv("MAR_DIR")
	if marDir == "" {
		marDir = "/data/mar"
	}
	// memfaultd PUTs to whatever absolute URL the prepare step returns, so this
	// must be a host the tablet can reach and trust.
	uploadBase := strings.TrimSuffix(os.Getenv("MEMFAULT_UPLOAD_BASE"), "/")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /analytics/v2/events", logHandler(lokiURL, http.StatusCreated, `{"message": "Success"}`))
	mux.HandleFunc("POST /v1/reports", logHandler(lokiURL, http.StatusOK, ""))
	mux.HandleFunc("POST /v2/reports", logHandler(lokiURL, http.StatusOK, ""))
	mux.HandleFunc("POST /report/v1", logHandler(lokiURL, http.StatusOK, ""))
	mux.HandleFunc("POST /v2/events", logHandler(lokiURL, http.StatusOK, ""))

	mux.HandleFunc("POST /api/v0/upload", memfaultPrepareHandler(lokiURL, uploadBase))
	mux.HandleFunc("PUT /api/v0/upload/file/{token}", memfaultFileHandler(lokiURL, marDir))
	mux.HandleFunc("POST /api/v0/upload/mar", logHandler(lokiURL, http.StatusOK, `{"data": {}}`))
	mux.HandleFunc("POST /api/v0/device-config", logHandler(lokiURL, http.StatusOK, deviceConfigResponse))

	log.Printf("listening on :%s", port)
	log.Fatal(http.ListenAndServe(":"+port, mux))
}

type analyticsBody struct {
	DeviceType      string `json:"device_type"`
	SoftwareVersion string `json:"software_version"`
	OSVersion       string `json:"os_version"`
	ProductType     string `json:"product_type"`
	Events          []struct {
		EventName       string         `json:"event_name"`
		EventProperties map[string]any `json:"event_properties"`
		EventTimestamp  int64          `json:"event_timestamp"`
	} `json:"events"`
	UserProperties map[string]string `json:"user_properties"`
}

func logHandler(lokiURL string, status int, responseBody string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		defer r.Body.Close()

		var entry any

		var ab analyticsBody
		if err := json.Unmarshal(body, &ab); err == nil && len(ab.Events) > 0 {
			for _, evt := range ab.Events {
				entry = map[string]any{
					"path":             r.URL.Path,
					"device_type":      ab.DeviceType,
					"software_version": ab.SoftwareVersion,
					"os_version":       ab.OSVersion,
					"event_name":       evt.EventName,
					"event_properties": evt.EventProperties,
					"event_timestamp":  evt.EventTimestamp,
					"user_agent":       r.Header.Get("User-Agent"),
				}
				entryJSON, _ := json.Marshal(entry)
				fmt.Println(string(entryJSON))
				if lokiURL != "" {
					go pushToLoki(lokiURL, r.URL.Path, evt.EventName, entryJSON)
				}
			}
		} else {
			entry = bodyEntry(r, body)
			entryJSON, _ := json.Marshal(entry)
			fmt.Println(string(entryJSON))
			if lokiURL != "" {
				go pushToLoki(lokiURL, r.URL.Path, "", entryJSON)
			}
		}

		if responseBody != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprint(w, responseBody)
		} else {
			w.WriteHeader(status)
		}
	}
}

func pushToLoki(lokiURL string, path string, eventName string, entryJSON []byte) {
	labels := map[string]string{
		"app":  "rm-ping-logger",
		"path": path,
	}
	if eventName != "" {
		labels["event_name"] = eventName
	}

	payload := lokiPush{
		Streams: []lokiStream{{
			Stream: labels,
			Values: [][]string{
				{fmt.Sprintf("%d", time.Now().UnixNano()), string(entryJSON)},
			},
		}},
	}

	data, err := json.Marshal(payload)
	if err != nil {
		log.Printf("loki marshal error: %v", err)
		return
	}

	resp, err := http.Post(lokiURL+"/loki/api/v1/push", "application/json", bytes.NewReader(data))
	if err != nil {
		log.Printf("loki push error: %v", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		log.Printf("loki push status %d: %s", resp.StatusCode, string(respBody))
	}
}

// Loki stores the entry as a JSON string, which replaces every byte that is not
// valid UTF-8 with U+FFFD. The protobuf report bodies from rM1 and rM2 only
// survive as base64.
func bodyEntry(r *http.Request, body []byte) map[string]any {
	sum := sha256.Sum256(body)
	entry := map[string]any{
		"path":        r.URL.Path,
		"user_agent":  r.Header.Get("User-Agent"),
		"body_len":    len(body),
		"body_sha256": hex.EncodeToString(sum[:]),
	}
	if utf8.Valid(body) {
		entry["body"] = string(body)
	} else {
		entry["body_b64"] = base64.StdEncoding.EncodeToString(body)
	}
	if key := r.Header.Get("Memfault-Project-Key"); key != "" {
		entry["memfault_project_key"] = key
	}
	return entry
}

// The shape memfaultd parses into DeviceConfigResponse. Anything it cannot parse
// is a fatal error on the device, and every resolution below "normal" makes the
// daemon send less.
const deviceConfigResponse = `{"data":{"config":{"memfault":{"sampling":{"debugging.resolution":"normal","logging.resolution":"normal","monitoring.resolution":"normal"}}},"revision":1,"completed":1}}`

// memfaultd uploads in three steps: prepare, PUT the archive to the returned
// URL, then commit the token. Returning our own URL keeps the archive here.
func memfaultPrepareHandler(lokiURL string, uploadBase string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		defer r.Body.Close()

		buf := make([]byte, 16)
		if _, err := rand.Read(buf); err != nil {
			http.Error(w, "token error", http.StatusInternalServerError)
			return
		}
		token := hex.EncodeToString(buf)

		entry := bodyEntry(r, body)
		entry["upload_token"] = token
		entryJSON, _ := json.Marshal(entry)
		fmt.Println(string(entryJSON))
		if lokiURL != "" {
			go pushToLoki(lokiURL, r.URL.Path, "", entryJSON)
		}

		base := uploadBase
		if base == "" {
			base = "https://" + r.Host
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"data":{"upload_url":%q,"token":%q}}`, base+"/api/v0/upload/file/"+token, token)
	}
}

func memfaultFileHandler(lokiURL string, marDir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		if strings.ContainsAny(token, "/.") || token == "" {
			http.Error(w, "bad token", http.StatusBadRequest)
			return
		}

		name := fmt.Sprintf("%s-%s.mar", time.Now().UTC().Format("20060102T150405Z"), token)
		if r.Header.Get("Content-Encoding") == "gzip" {
			name += ".gz"
		}
		path := filepath.Join(marDir, name)

		if err := os.MkdirAll(marDir, 0o755); err != nil {
			log.Printf("mar dir error: %v", err)
			http.Error(w, "storage error", http.StatusInternalServerError)
			return
		}
		f, err := os.Create(path)
		if err != nil {
			log.Printf("mar create error: %v", err)
			http.Error(w, "storage error", http.StatusInternalServerError)
			return
		}
		hash := sha256.New()
		size, err := io.Copy(f, io.TeeReader(r.Body, hash))
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			log.Printf("mar write error: %v %v", err, closeErr)
			http.Error(w, "storage error", http.StatusInternalServerError)
			return
		}

		entry := map[string]any{
			"path":         r.URL.Path,
			"user_agent":   r.Header.Get("User-Agent"),
			"upload_token": token,
			"mar_file":     name,
			"body_len":     size,
			"body_sha256":  hex.EncodeToString(hash.Sum(nil)),
		}
		entryJSON, _ := json.Marshal(entry)
		fmt.Println(string(entryJSON))
		if lokiURL != "" {
			go pushToLoki(lokiURL, "/api/v0/upload/file", "", entryJSON)
		}

		w.WriteHeader(http.StatusOK)
	}
}
