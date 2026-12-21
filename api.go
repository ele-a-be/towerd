//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	opsNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,60}$`)
	apolloAllowed  = map[string]bool{"sunshine.conf": true, "apps.json": true}
)

type apiError struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (d *daemon) loadAPIToken() string {
	raw, err := os.ReadFile(d.cfg.APITokenFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (d *daemon) apiAuthorized(r *http.Request) bool {
	token := d.loadAPIToken()
	if token == "" {
		return false
	}
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	provided := strings.TrimSpace(strings.TrimPrefix(header, prefix))
	return subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1
}

func (d *daemon) startAPI(ctx context.Context) {
	listen := strings.TrimSpace(d.cfg.APIListen)
	if listen == "" {
		d.log.printf("ops API disabled (empty api_listen)")
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": towerdVersion, "service": "towerd"})
	})
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			if d.loadAPIToken() == "" {
				writeJSON(w, http.StatusServiceUnavailable, apiError{Error: "ops API token is not configured"})
				return
			}
			if !d.apiAuthorized(r) {
				writeJSON(w, http.StatusUnauthorized, apiError{Error: "unauthorized"})
				return
			}
			next(w, r)
			d.log.printf("api %s %s %s", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
		}
	}
	mux.HandleFunc("GET /api/status", auth(d.handleAPIStatus))
	mux.HandleFunc("GET /api/metrics", auth(d.handleAPIMetrics))
	mux.HandleFunc("POST /api/apollo/restart", auth(d.handleAPIRestartApollo))
	mux.HandleFunc("POST /api/config/apply", auth(d.handleAPIConfigApply))
	mux.HandleFunc("POST /api/config/restore", auth(d.handleAPIConfigRestore))
	mux.HandleFunc("POST /api/ops/run", auth(d.handleAPIOpsRun))
	mux.HandleFunc("POST /api/tower/force-mode", auth(d.handleAPIForceMode))
	mux.HandleFunc("POST /api/admin/update", auth(d.handleAPIUpdate))
	server := &http.Server{
		Addr:              listen,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      35 * time.Minute,
		IdleTimeout:       90 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	d.log.printf("ops API listening on %s", listen)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		d.log.printf("ops API failed: %v", err)
	}
}

func (d *daemon) currentStatus() status {
	busy, reason, force := d.detect()
	return status{
		Time:      time.Now().Format(time.RFC3339),
		Busy:      busy,
		Reason:    reason,
		VMState:   vmState(d.cfg.VMName),
		ForceMode: force,
	}
}

func (d *daemon) handleAPIStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version": towerdVersion,
		"status":  d.currentStatus(),
		"config": map[string]any{
			"vm_name":               d.cfg.VMName,
			"apollo_process":        d.cfg.ApolloProcess,
			"apollo_service":        d.cfg.ApolloService,
			"apollo_config_dir":     d.cfg.ApolloConfigDir,
			"ops_dir":               d.cfg.OpsDir,
			"poll_interval_seconds": d.cfg.PollIntervalSeconds,
			"idle_grace_seconds":    d.cfg.IdleGraceSeconds,
		},
	})
}

type gpuMetric struct {
	Name      string  `json:"name"`
	UtilGPU   float64 `json:"util_gpu"`
	MemUsedMB float64 `json:"mem_used_mb"`
	MemTotal  float64 `json:"mem_total_mb"`
	TempC     float64 `json:"temp_c"`
	PowerW    float64 `json:"power_w"`
	ClockSM   float64 `json:"clock_sm_mhz"`
	ClockMem  float64 `json:"clock_mem_mhz"`
}

func parseGPUCSV(line string) gpuMetric {
	parts := strings.Split(line, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	metric := gpuMetric{}
	if len(parts) > 0 {
		metric.Name = parts[0]
	}
	parse := func(index int) float64 {
		if index >= len(parts) {
			return 0
		}
		value, _ := strconv.ParseFloat(strings.TrimSpace(parts[index]), 64)
		return value
	}
	metric.UtilGPU = parse(1)
	metric.MemUsedMB = parse(2)
	metric.MemTotal = parse(3)
	metric.TempC = parse(4)
	metric.PowerW = parse(5)
	metric.ClockSM = parse(6)
	metric.ClockMem = parse(7)
	return metric
}

func (d *daemon) collectGPU() ([]gpuMetric, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	exe := `C:\Windows\System32\nvidia-smi.exe`
	if _, err := os.Stat(exe); err != nil {
		exe = "nvidia-smi"
	}
	out, err := exec.CommandContext(ctx, exe,
		"--query-gpu=name,utilization.gpu,memory.used,memory.total,temperature.gpu,power.draw,clocks.sm,clocks.mem",
		"--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil, err.Error()
	}
	var metrics []gpuMetric
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		metrics = append(metrics, parseGPUCSV(line))
	}
	return metrics, ""
}

func (d *daemon) handleAPIMetrics(w http.ResponseWriter, _ *http.Request) {
	gpus, gpuErr := d.collectGPU()
	procs, _ := listProcesses()
	relevant := make([]map[string]any, 0)
	interesting := map[string]bool{
		"sunshine": true, "sunshinesvc": true, "g1r-win64-shipping": true,
		"steam": true, "steamwebhelper": true, "steamservice": true, "towerd": true,
	}
	for _, proc := range procs {
		name := strings.ToLower(strings.TrimSuffix(proc.Name, ".exe"))
		if interesting[name] {
			relevant = append(relevant, map[string]any{"pid": proc.PID, "name": proc.Name, "path": proc.Path})
		}
	}
	streamActive, streamReason := detectApolloStream(procs, d.cfg)
	serviceStatus, _ := powerShell(fmt.Sprintf("(Get-Service -Name '%s' -ErrorAction SilentlyContinue).Status", psQuote(d.cfg.ApolloService)), 8*time.Second)
	response := map[string]any{
		"version":        towerdVersion,
		"time":           time.Now().Format(time.RFC3339),
		"status":         d.currentStatus(),
		"gpus":           gpus,
		"processes":      relevant,
		"apollo_stream":  streamActive,
		"apollo_reason":  streamReason,
		"apollo_service": strings.TrimSpace(serviceStatus),
	}
	if gpuErr != "" {
		response["gpu_error"] = gpuErr
	}
	writeJSON(w, http.StatusOK, response)
}

func (d *daemon) restartApollo() error {
	script := fmt.Sprintf("Restart-Service -Name '%s' -Force -ErrorAction Stop; Start-Sleep -Seconds 2; (Get-Service -Name '%s').Status", psQuote(d.cfg.ApolloService), psQuote(d.cfg.ApolloService))
	out, err := powerShell(script, 45*time.Second)
	if err != nil {
		return fmt.Errorf("restart %s: %w: %s", d.cfg.ApolloService, err, out)
	}
	return nil
}

func (d *daemon) handleAPIRestartApollo(w http.ResponseWriter, _ *http.Request) {
	if err := d.restartApollo(); err != nil {
		writeJSON(w, http.StatusBadGateway, apiError{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": d.cfg.ApolloService, "status": d.currentStatus()})
}

type configApplyRequest struct {
	Apollo        map[string]string `json:"apollo"`
	Ops           map[string]string `json:"ops"`
	Data          map[string]string `json:"data"`
	TowerdConfig  string            `json:"towerd_config"`
	RestartApollo bool              `json:"restart_apollo"`
	RestartTowerd bool              `json:"restart_towerd"`
}

func backupFile(src, backupDir, name string, stamp string) (string, error) {
	raw, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	targetDir := filepath.Join(backupDir, stamp)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", err
	}
	target := filepath.Join(targetDir, name)
	if err := os.WriteFile(target, raw, 0o644); err != nil {
		return "", err
	}
	return target, nil
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (d *daemon) handleAPIConfigApply(w http.ResponseWriter, r *http.Request) {
	var req configApplyRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid config payload"})
		return
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	written := make([]string, 0)
	backups := make([]string, 0)
	for name, encoded := range req.Apollo {
		if !apolloAllowed[name] {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "file not allowed: " + name})
			return
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid base64 for " + name})
			return
		}
		target := filepath.Join(d.cfg.ApolloConfigDir, name)
		backup, err := backupFile(target, filepath.Join(d.cfg.BackupDir, "apollo"), name, stamp)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "backup " + name + ": " + err.Error()})
			return
		}
		if backup != "" {
			backups = append(backups, backup)
		}
		if err := writeAtomic(target, data, 0o644); err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "write " + name + ": " + err.Error()})
			return
		}
		written = append(written, target)
	}
	for name, encoded := range req.Ops {
		if !opsNamePattern.MatchString(strings.TrimSuffix(name, ".ps1")) || !strings.HasSuffix(name, ".ps1") {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "ops script name not allowed: " + name})
			return
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid base64 for " + name})
			return
		}
		target := filepath.Join(d.cfg.OpsDir, name)
		backup, err := backupFile(target, filepath.Join(d.cfg.BackupDir, "ops"), name, stamp)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "backup " + name + ": " + err.Error()})
			return
		}
		if backup != "" {
			backups = append(backups, backup)
		}
		if err := writeAtomic(target, data, 0o644); err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "write " + name + ": " + err.Error()})
			return
		}
		written = append(written, target)
	}
	for name, encoded := range req.Data {
		if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,80}$`).MatchString(name) {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "data file name not allowed: " + name})
			return
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid base64 for " + name})
			return
		}
		target := filepath.Join(d.cfg.DataDir, name)
		backup, err := backupFile(target, filepath.Join(d.cfg.BackupDir, "data"), name, stamp)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "backup " + name + ": " + err.Error()})
			return
		}
		if backup != "" {
			backups = append(backups, backup)
		}
		if err := writeAtomic(target, data, 0o644); err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "write " + name + ": " + err.Error()})
			return
		}
		written = append(written, target)
	}
	if req.TowerdConfig != "" {
		data, err := base64.StdEncoding.DecodeString(req.TowerdConfig)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid base64 for towerd config"})
			return
		}
		var check Config
		if err := json.Unmarshal(data, &check); err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid towerd config: " + err.Error()})
			return
		}
		backup, err := backupFile(configPath, filepath.Join(d.cfg.BackupDir, "config"), "config.json", stamp)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "backup towerd config: " + err.Error()})
			return
		}
		if backup != "" {
			backups = append(backups, backup)
		}
		if err := writeAtomic(configPath, data, 0o644); err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "write towerd config: " + err.Error()})
			return
		}
		written = append(written, configPath)
	}
	restarted := false
	if req.RestartApollo {
		if err := d.restartApollo(); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "written": written, "backups": backups})
			return
		}
		restarted = true
	}
	towerdRestart := false
	if req.RestartTowerd {
		if err := d.scheduleRestart(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "written": written, "backups": backups})
			return
		}
		towerdRestart = true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                       true,
		"written":                  written,
		"backups":                  backups,
		"apollo_restarted":         restarted,
		"towerd_restart_scheduled": towerdRestart,
		"status":                   d.currentStatus(),
	})
}

func (d *daemon) scheduleRestart() error {
	scriptPath := `C:\ProgramData\towerd\restart.ps1`
	script := `Start-Sleep -Seconds 2
Stop-Service -Name 'towerd' -Force
Start-Sleep -Seconds 2
Start-Service -Name 'towerd'
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		return err
	}
	cmd := exec.Command("powershell.exe", "-NoProfile", "-WindowStyle", "Hidden", "-ExecutionPolicy", "Bypass", "-File", scriptPath)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

type configRestoreRequest struct {
	Backups       []string `json:"backups"`
	RestartApollo bool     `json:"restart_apollo"`
	RestartTowerd bool     `json:"restart_towerd"`
}

func (d *daemon) handleAPIConfigRestore(w http.ResponseWriter, r *http.Request) {
	var req configRestoreRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid restore payload"})
		return
	}
	if len(req.Backups) == 0 {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "no backups provided"})
		return
	}
	if len(req.Backups) > 100 {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "too many backups"})
		return
	}
	backupRoot := filepath.Clean(d.cfg.BackupDir)
	stamp := time.Now().UTC().Format("20060102T150405Z")
	restored := make([]string, 0)
	for _, rawPath := range req.Backups {
		clean := filepath.Clean(rawPath)
		rel, err := filepath.Rel(backupRoot, clean)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "backup path outside backup dir: " + rawPath})
			return
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) < 3 {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid backup path: " + rawPath})
			return
		}
		info, err := os.Stat(clean)
		if err != nil || info.IsDir() {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "backup not found: " + rawPath})
			return
		}
		var target string
		switch parts[0] {
		case "apollo":
			name := parts[len(parts)-1]
			if !apolloAllowed[name] {
				writeJSON(w, http.StatusBadRequest, apiError{Error: "file not allowed: " + name})
				return
			}
			target = filepath.Join(d.cfg.ApolloConfigDir, name)
		case "ops":
			name := parts[len(parts)-1]
			if !opsNamePattern.MatchString(strings.TrimSuffix(name, ".ps1")) || !strings.HasSuffix(name, ".ps1") {
				writeJSON(w, http.StatusBadRequest, apiError{Error: "ops script name not allowed: " + name})
				return
			}
			target = filepath.Join(d.cfg.OpsDir, name)
		case "data":
			name := parts[len(parts)-1]
			if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,80}$`).MatchString(name) {
				writeJSON(w, http.StatusBadRequest, apiError{Error: "data file name not allowed: " + name})
				return
			}
			target = filepath.Join(d.cfg.DataDir, name)
		case "config":
			if parts[len(parts)-1] != "config.json" {
				writeJSON(w, http.StatusBadRequest, apiError{Error: "config backup must be config.json"})
				return
			}
			target = configPath
		default:
			writeJSON(w, http.StatusBadRequest, apiError{Error: "unsupported backup category: " + parts[0]})
			return
		}
		data, err := os.ReadFile(clean)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "read backup " + rawPath + ": " + err.Error()})
			return
		}
		if parts[0] == "config" {
			var check Config
			if err := json.Unmarshal(data, &check); err != nil {
				writeJSON(w, http.StatusBadRequest, apiError{Error: "backup config.json is invalid: " + err.Error()})
				return
			}
		}
		if _, err := backupFile(target, filepath.Join(d.cfg.BackupDir, "pre-restore"), filepath.Base(target), stamp); err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "backup current " + filepath.Base(target) + ": " + err.Error()})
			return
		}
		if err := writeAtomic(target, data, 0o644); err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "restore " + filepath.Base(target) + ": " + err.Error()})
			return
		}
		restored = append(restored, target)
	}
	restarted := false
	if req.RestartApollo {
		if err := d.restartApollo(); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "restored": restored})
			return
		}
		restarted = true
	}
	towerdRestart := false
	if req.RestartTowerd {
		if err := d.scheduleRestart(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "restored": restored})
			return
		}
		towerdRestart = true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                       true,
		"restored":                 restored,
		"apollo_restarted":         restarted,
		"towerd_restart_scheduled": towerdRestart,
	})
}

type opsRunRequest struct {
	Name           string   `json:"name"`
	Args           []string `json:"args"`
	TimeoutSeconds int      `json:"timeout_seconds"`
	Interactive    bool     `json:"interactive"`
}

func (d *daemon) handleAPIOpsRun(w http.ResponseWriter, r *http.Request) {
	var req opsRunRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid ops payload"})
		return
	}
	req.Name = strings.TrimSuffix(strings.TrimSpace(req.Name), ".ps1")
	if !opsNamePattern.MatchString(req.Name) {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid ops name"})
		return
	}
	script := filepath.Join(d.cfg.OpsDir, req.Name+".ps1")
	if info, err := os.Stat(script); err != nil || info.IsDir() {
		writeJSON(w, http.StatusNotFound, apiError{Error: "ops script not found: " + req.Name})
		return
	}
	if len(req.Args) > 30 {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "too many args"})
		return
	}
	for _, arg := range req.Args {
		if len(arg) > 500 {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "arg too long"})
			return
		}
	}
	timeout := req.TimeoutSeconds
	if timeout <= 0 {
		timeout = 120
	}
	if timeout > 1800 {
		timeout = 1800
	}
	start := time.Now()
	if req.Interactive {
		exitCode, output, err := d.runInteractiveOps(req.Name, req.Args, timeout)
		if err != nil && output == "" {
			writeJSON(w, http.StatusBadGateway, apiError{Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":          exitCode == 0 && err == nil,
			"exit_code":   exitCode,
			"output":      output,
			"duration_ms": time.Since(start).Milliseconds(),
			"name":        req.Name,
			"interactive": true,
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(timeout)*time.Second)
	defer cancel()
	args := []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", script}
	args = append(args, req.Args...)
	cmd := exec.CommandContext(ctx, "powershell.exe", args...)
	var out bytes.Buffer
	cmd.Stdout = &limitedWriter{buf: &out, remaining: 256 << 10}
	cmd.Stderr = cmd.Stdout
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			exitCode = 124
		} else {
			exitCode = 1
		}
	}
	output := out.String()
	if len(output) > 200<<10 {
		output = output[:200<<10] + "\n[truncated]"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          err == nil,
		"exit_code":   exitCode,
		"output":      output,
		"duration_ms": time.Since(start).Milliseconds(),
		"name":        req.Name,
	})
}

type interactiveJob struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Args           []string `json:"args"`
	TimeoutSeconds int      `json:"timeout_seconds"`
	CreatedAt      string   `json:"created_at"`
}

type interactiveResult struct {
	OK       bool   `json:"ok"`
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
	Name     string `json:"name"`
}

func (d *daemon) runInteractiveOps(name string, args []string, timeoutSeconds int) (int, string, error) {
	jobsDir := `C:\ProgramData\towerd\jobs`
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		return 1, "", err
	}
	id := "job-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	job := interactiveJob{ID: id, Name: name, Args: args, TimeoutSeconds: timeoutSeconds, CreatedAt: time.Now().Format(time.RFC3339)}
	raw, _ := json.Marshal(job)
	jobPath := filepath.Join(jobsDir, id+".json")
	if err := writeAtomic(jobPath, raw, 0o644); err != nil {
		return 1, "", err
	}
	// Trigger the interactive runner scheduled task; if it is already running,
	// the single-instance mutex makes the new instance exit and the existing
	// runner picks up the job.
	_ = exec.Command("schtasks.exe", "/Run", "/TN", "ele-a-be-interactive-runner").Run()
	resultPath := filepath.Join(jobsDir, id+".result.json")
	deadline := time.Now().Add(time.Duration(timeoutSeconds+15) * time.Second)
	for time.Now().Before(deadline) {
		if rawResult, err := os.ReadFile(resultPath); err == nil {
			var result interactiveResult
			if json.Unmarshal(rawResult, &result) == nil {
				_ = os.Remove(jobPath)
				_ = os.Remove(resultPath)
				output := result.Output
				if len(output) > 8<<20 {
					output = output[:8<<20] + "\n[truncated]"
				}
				return result.ExitCode, output, nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	_ = os.Remove(jobPath)
	return 124, "", fmt.Errorf("interactive runner timed out (task ele-a-be-interactive-runner)")
}

type limitedWriter struct {
	buf       *bytes.Buffer
	remaining int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.remaining <= 0 {
		return len(p), nil
	}
	if len(p) > l.remaining {
		l.buf.Write(p[:l.remaining])
		l.remaining = 0
		return len(p), nil
	}
	l.buf.Write(p)
	l.remaining -= len(p)
	return len(p), nil
}

func (d *daemon) handleAPIForceMode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid force-mode payload"})
		return
	}
	mode := strings.ToLower(strings.TrimSpace(body.Mode))
	switch mode {
	case "", "auto":
		if err := os.Remove(d.cfg.ForceModeFile); err != nil && !os.IsNotExist(err) {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
			return
		}
	case "busy", "idle":
		if err := writeAtomic(d.cfg.ForceModeFile, []byte(mode+"\n"), 0o644); err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
			return
		}
	default:
		writeJSON(w, http.StatusBadRequest, apiError{Error: "mode must be busy, idle or auto"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": d.currentStatus()})
}

func (d *daemon) handleAPIUpdate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL    string `json:"url"`
		SHA256 string `json:"sha256"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid update payload"})
		return
	}
	allowedPrefix := "https://github.com/ele-a-be/towerd/releases/download/"
	if !strings.HasPrefix(body.URL, allowedPrefix) || strings.Contains(body.URL, "..") {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "update URL must be an ele-a-be/towerd release asset"})
		return
	}
	expected, err := hex.DecodeString(strings.TrimSpace(body.SHA256))
	if err != nil || len(expected) != sha256.Size {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "sha256 must be 64 hex characters"})
		return
	}
	client := &http.Client{Timeout: 2 * time.Minute}
	resp, err := client.Get(body.URL)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, apiError{Error: "download failed: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		writeJSON(w, http.StatusBadGateway, apiError{Error: "download returned HTTP " + strconv.Itoa(resp.StatusCode)})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 100<<20))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, apiError{Error: "read update: " + err.Error()})
		return
	}
	sum := sha256.Sum256(raw)
	if subtle.ConstantTimeCompare(sum[:], expected) != 1 {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "sha256 mismatch"})
		return
	}
	newExe := `C:\ProgramData\towerd\towerd.exe.new`
	if err := os.WriteFile(newExe, raw, 0o755); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "write new binary: " + err.Error()})
		return
	}
	scriptPath := `C:\ProgramData\towerd\self-update.ps1`
	script := `Start-Sleep -Seconds 3
Stop-Service -Name 'towerd' -Force
Start-Sleep -Seconds 2
$prev = 'C:\ProgramData\towerd\towerd.exe.prev'
$exe = 'C:\ProgramData\towerd\towerd.exe'
$new = 'C:\ProgramData\towerd\towerd.exe.new'
if (Test-Path -LiteralPath $exe) { Copy-Item -LiteralPath $exe -Destination $prev -Force }
Copy-Item -LiteralPath $new -Destination $exe -Force
try { Start-Service -Name 'towerd' } catch { }
$ok = $false
for ($i = 0; $i -lt 10; $i++) {
    Start-Sleep -Seconds 1
    try {
        $r = Invoke-WebRequest -UseBasicParsing -TimeoutSec 2 -Uri 'http://127.0.0.1:47991/healthz'
        if ($r.StatusCode -eq 200) { $ok = $true; break }
    } catch { }
}
if (-not $ok) {
    if (Test-Path -LiteralPath $prev) { Copy-Item -LiteralPath $prev -Destination $exe -Force }
    try { Start-Service -Name 'towerd' } catch { }
    try { Set-Content -LiteralPath 'C:\ProgramData\towerd\update-failed.txt' -Value ('update failed at ' + (Get-Date).ToString('o')) -Encoding ASCII } catch { }
} else {
    try { Remove-Item -LiteralPath 'C:\ProgramData\towerd\update-failed.txt' -Force -ErrorAction SilentlyContinue } catch { }
}
Remove-Item -LiteralPath $new -Force -ErrorAction SilentlyContinue
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "write updater: " + err.Error()})
		return
	}
	cmd := exec.Command("powershell.exe", "-NoProfile", "-WindowStyle", "Hidden", "-ExecutionPolicy", "Bypass", "-File", scriptPath)
	if err := cmd.Start(); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "start updater: " + err.Error()})
		return
	}
	go func() { _ = cmd.Wait() }()
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "updating": true, "sha256": body.SHA256})
}
