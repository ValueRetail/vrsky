package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/ValueRetail/vrsky/pkg/crypto"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
)

// Aux HTTP handler served on the SDK auxiliary HTTP port (WORKER_HTTP_PORT, 9210
// in compose). Registered in Configure via RegisterHTTPHandler. Lets the
// management-api's POST /api/v1/connections/test verify SFTP credentials against
// a draft config (#82).

func writeTestJSON(w http.ResponseWriter, status int, body map[string]interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// testGate gates the method; returns true if the caller should stop. No CORS:
// only the management API calls these endpoints (#753).
func testGate(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return true
	}
	return false
}

// handleTestConnection dials the draft SFTP config and lists the remote dir.
func (s *sftpConsumer) handleTestConnection() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if testGate(w, r) {
			return
		}
		var cfg SFTPConfig
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			writeTestJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "invalid JSON request body"})
			return
		}
		if cfg.Host == "" || cfg.Username == "" {
			writeTestJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "host and username are required"})
			return
		}
		if cfg.Password == "" && cfg.PrivateKey == "" {
			writeTestJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "set a password or a private key"})
			return
		}
		// A dial error names the address the host resolved to and the
		// resolver: the caller gets TenantText (#819).
		conn, err := s.dial(&cfg)
		if err != nil {
			writeTestJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": safeurl.TenantTextLogged(s.logger, "test connection failed", err)})
			return
		}
		defer conn.Close()

		dir := cfg.RemoteDir
		if dir == "" {
			dir = "."
		}
		files, err := conn.List(dir)
		if err != nil {
			writeTestJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": "connected, but listing " + dir + " failed: " + safeurl.TenantTextLogged(s.logger, "test connection: list failed", err)})
			return
		}
		names := make([]string, 0, len(files))
		for i, f := range files {
			if i >= 20 {
				break
			}
			names = append(names, f.Name)
		}
		writeTestJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "sample": names})
	}
}

// handleSampleData dials the draft SFTP config, reads the first file in the
// remote dir (matching the optional glob, and not a temp name the poller skips,
// #601), parses it, and returns a structure
// preview — so the UI's filter/converter can show fields before the pipeline is
// deployed. tenant_id (optional) resolves <field>_secret_id references.
func (s *sftpConsumer) handleSampleData() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if testGate(w, r) {
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeTestJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "read body: " + err.Error()})
			return
		}
		var meta struct {
			TenantID string `json:"tenant_id"`
		}
		_ = json.Unmarshal(raw, &meta)
		cfgJSON := json.RawMessage(raw)
		if meta.TenantID != "" && s.db != nil {
			// Only the credential fields resolve; a placeholder anywhere else
			// is refused, naming the setting (#853).
			resolved, rerr := crypto.ResolveBlockSecrets(r.Context(), crypto.NewSQLSecretReader(s.db), meta.TenantID, "sftp", cfgJSON)
			if rerr != nil {
				writeTestJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": "could not read the stored credentials: " + safeurl.TenantTextLogged(s.logger, "sample data: credentials not read", rerr)})
				return
			}
			cfgJSON = resolved
		}
		var cfg SFTPConfig
		if err := json.Unmarshal(cfgJSON, &cfg); err != nil {
			writeTestJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": "invalid SFTP config: " + err.Error()})
			return
		}
		if cfg.Host == "" || cfg.Username == "" {
			writeTestJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": "host and username are required"})
			return
		}
		conn, err := s.dial(&cfg)
		if err != nil {
			writeTestJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": safeurl.TenantTextLogged(s.logger, "sample data: dial failed", err)})
			return
		}
		defer conn.Close()

		dir := cfg.RemoteDir
		if dir == "" {
			dir = "."
		}
		files, err := conn.List(dir)
		if err != nil {
			writeTestJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": "listing " + dir + " failed: " + safeurl.TenantTextLogged(s.logger, "sample data: list failed", err)})
			return
		}
		var chosen string
		for _, f := range files {
			if cfg.FilePattern != "" {
				if ok, _ := path.Match(cfg.FilePattern, f.Name); !ok {
					continue
				}
			}
			if isTempName(f.Name) && !patternNamesTemp(cfg.FilePattern) {
				// The poller leaves these alone until they are renamed
				// (#590), so the preview must not show one (#601).
				continue
			}
			chosen = f.Name
			break
		}
		if chosen == "" {
			writeTestJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": "no files in " + dir + " to sample yet"})
			return
		}
		data, err := conn.Read(path.Join(dir, chosen))
		if err != nil {
			writeTestJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": "read " + chosen + ": " + safeurl.TenantTextLogged(s.logger, "sample data: read failed", err)})
			return
		}
		if len(data) > 256*1024 {
			data = data[:256*1024]
		}
		writeTestJSON(w, http.StatusOK, sampleFromFileBytes(chosen, data))
	}
}

// sampleFromFileBytes turns raw file bytes into a {ok,filename,data|columns}
// preview: parsed JSON when it looks like JSON, header+first-row for CSV/TSV,
// else a plain-text envelope. (cloud-storage has its own sampleFromObject,
// which keys off the store's returned content-type.)
func sampleFromFileBytes(filename string, data []byte) map[string]interface{} {
	resp := map[string]interface{}{"ok": true, "filename": filename}
	trimmed := bytes.TrimSpace(data)
	ct := detectContentType(filename, data)
	if ct == "application/json" || (len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')) {
		var parsed interface{}
		if err := json.Unmarshal(trimmed, &parsed); err == nil {
			resp["data"] = parsed
			return resp
		}
	}
	ext := strings.ToLower(path.Ext(filename))
	if ext == ".csv" || ext == ".tsv" {
		delim := ','
		if ext == ".tsv" {
			delim = '\t'
		}
		if headers, row := parseCSVSample(data, delim); len(headers) > 0 {
			resp["columns"] = headers
			resp["data"] = row
			return resp
		}
	}
	resp["data"] = map[string]string{"text": string(data), "content_type": ct}
	return resp
}

// parseCSVSample reads the header row + first data row, returning the header
// names and a header→value map (empty strings when there is no data row).
func parseCSVSample(data []byte, delim rune) ([]string, map[string]string) {
	rd := csv.NewReader(bytes.NewReader(data))
	rd.Comma = delim
	rd.FieldsPerRecord = -1
	rd.LazyQuotes = true
	header, err := rd.Read()
	if err != nil || len(header) == 0 {
		return nil, nil
	}
	for i := range header {
		header[i] = strings.TrimSpace(header[i])
	}
	row := make(map[string]string, len(header))
	for _, h := range header {
		row[h] = ""
	}
	if rec, err := rd.Read(); err == nil {
		for i, h := range header {
			if i < len(rec) {
				row[h] = rec[i]
			}
		}
	}
	return header, row
}
