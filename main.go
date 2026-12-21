//go:build windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

const (
	configDir  = `C:\ProgramData\towerd`
	configPath = `C:\ProgramData\towerd\config.json`
	logPath    = `C:\ProgramData\towerd\towerd.log`
	statusPath = `C:\ProgramData\towerd\status.json`
	forcePath  = `C:\ProgramData\towerd\force-mode.txt`
)

var towerdVersion = "0.2.0"

type Config struct {
	VMName              string   `json:"vm_name"`
	PollIntervalSeconds int      `json:"poll_interval_seconds"`
	IdleGraceSeconds    int      `json:"idle_grace_seconds"`
	GamePathPrefixes    []string `json:"game_path_prefixes"`
	GameExcludeNames    []string `json:"game_exclude_names"`
	ApolloProcess       string   `json:"apollo_process"`
	ForceModeFile       string   `json:"force_mode_file"`
	LogFile             string   `json:"log_file"`
	StatusFile          string   `json:"status_file"`
	APIListen           string   `json:"api_listen"`
	APITokenFile        string   `json:"api_token_file"`
	ApolloConfigDir     string   `json:"apollo_config_dir"`
	ApolloService       string   `json:"apollo_service"`
	OpsDir              string   `json:"ops_dir"`
	DataDir             string   `json:"data_dir"`
	BackupDir           string   `json:"backup_dir"`
}

func defaultConfig() Config {
	return Config{
		VMName:              "tower-worker",
		PollIntervalSeconds: 5,
		IdleGraceSeconds:    75,
		GamePathPrefixes: []string{
			`E:\GAMES\`,
			`C:\Riot Games\`,
		},
		GameExcludeNames: []string{
			"RiotClientServices.exe",
			"RiotClientCrashHandler.exe",
			"LeagueClient.exe",
			"LeagueClientUx.exe",
			"LeagueClientUxRender.exe",
			"LeagueCrashHandler64.exe",
		},
		ApolloProcess:   "sunshine",
		ForceModeFile:   forcePath,
		LogFile:         logPath,
		StatusFile:      statusPath,
		APIListen:       "0.0.0.0:47991",
		APITokenFile:    `C:\ProgramData\towerd\api-token`,
		ApolloConfigDir: `C:\Program Files\Apollo\config`,
		ApolloService:   "ApolloService",
		OpsDir:          `C:\ProgramData\towerd\ops`,
		DataDir:         `C:\ProgramData\towerd\data`,
		BackupDir:       `C:\ProgramData\towerd\backups`,
	}
}

func loadConfig() (Config, error) {
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return Config{}, err
	}
	if raw, err := os.ReadFile(configPath); err == nil {
		cfg := defaultConfig()
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return Config{}, fmt.Errorf("parse config: %w", err)
		}
		if cfg.PollIntervalSeconds < 1 {
			cfg.PollIntervalSeconds = 5
		}
		if cfg.IdleGraceSeconds < 0 {
			cfg.IdleGraceSeconds = 75
		}
		return cfg, nil
	} else if !os.IsNotExist(err) {
		return Config{}, err
	}
	cfg := defaultConfig()
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(configPath, raw, 0o644); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

type fileLogger struct {
	mu   sync.Mutex
	path string
}

func (l *fileLogger) printf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = os.MkdirAll(filepath.Dir(l.path), 0o755)
	if info, err := os.Stat(l.path); err == nil && info.Size() > 5*1024*1024 {
		_ = os.Remove(l.path + ".1")
		_ = os.Rename(l.path, l.path+".1")
	}
	file, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer file.Close()
	line := fmt.Sprintf("%s %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, args...))
	_, _ = file.WriteString(line)
}

type procInfo struct {
	PID  uint32
	Name string
	Path string
}

func listProcesses() ([]procInfo, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snapshot, &entry); err != nil {
		return nil, err
	}
	var out []procInfo
	for {
		name := windows.UTF16ToString(entry.ExeFile[:])
		out = append(out, procInfo{PID: entry.ProcessID, Name: name, Path: processPath(entry.ProcessID)})
		if err := windows.Process32Next(snapshot, &entry); err != nil {
			break
		}
	}
	return out, nil
}

func processPath(pid uint32) string {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(handle)
	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(handle, 0, &buf[0], &size); err != nil {
		return ""
	}
	return windows.UTF16ToString(buf[:size])
}

func detectGame(procs []procInfo, cfg Config) (bool, string) {
	prefixes := make([]string, 0, len(cfg.GamePathPrefixes))
	for _, prefix := range cfg.GamePathPrefixes {
		prefix = strings.ToLower(prefix)
		if !strings.HasSuffix(prefix, `\`) {
			prefix += `\`
		}
		prefixes = append(prefixes, prefix)
	}
	excluded := map[string]bool{}
	for _, name := range cfg.GameExcludeNames {
		excluded[strings.ToLower(name)] = true
	}
	for _, proc := range procs {
		if proc.Path == "" {
			continue
		}
		lowerName := strings.ToLower(proc.Name)
		if excluded[lowerName] {
			continue
		}
		lowerPath := strings.ToLower(proc.Path)
		for _, prefix := range prefixes {
			if strings.HasPrefix(lowerPath, prefix) {
				return true, "game process: " + proc.Path
			}
		}
	}
	return false, ""
}

// apolloStreamPort reports whether a local TCP port belongs to the Apollo
// streaming/control port range. Outbound connections from Sunshine (update
// checks, telemetry, webhooks) use ephemeral local ports and must not be
// mistaken for an active client stream.
func apolloStreamPort(port int) bool {
	if port >= 47998 && port <= 48010 {
		return true
	}
	switch port {
	case 47984, 47989, 47990:
		return true
	}
	return false
}

func detectApolloStream(procs []procInfo, cfg Config) (bool, string) {
	apolloPIDs := map[string]bool{}
	for _, proc := range procs {
		name := strings.TrimSuffix(strings.ToLower(proc.Name), ".exe")
		if name == strings.ToLower(cfg.ApolloProcess) {
			apolloPIDs[strconv.FormatUint(uint64(proc.PID), 10)] = true
		}
	}
	if len(apolloPIDs) == 0 {
		return false, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "netstat", "-ano", "-p", "tcp").Output()
	if err != nil {
		return false, ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || !strings.EqualFold(fields[0], "TCP") {
			continue
		}
		if !strings.EqualFold(fields[3], "ESTABLISHED") {
			continue
		}
		if !apolloPIDs[fields[len(fields)-1]] {
			continue
		}
		local := fields[1]
		if idx := strings.LastIndex(local, ":"); idx >= 0 {
			local = local[idx+1:]
		}
		port, err := strconv.Atoi(local)
		if err != nil || !apolloStreamPort(port) {
			continue
		}
		return true, "Apollo stream active: " + fields[1] + " -> " + fields[2]
	}
	return false, ""
}

func readForceMode(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	value := strings.ToLower(strings.TrimSpace(string(raw)))
	if value == "busy" || value == "idle" {
		return value
	}
	return ""
}

func powerShell(script string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func psQuote(value string) string {
	return strings.ReplaceAll(value, "'", "''")
}

func vmState(name string) string {
	out, err := powerShell(fmt.Sprintf("(Get-VM -Name '%s' -ErrorAction Stop).State", psQuote(name)), 15*time.Second)
	if err != nil {
		return "unknown"
	}
	lines := strings.Fields(out)
	if len(lines) == 0 {
		return "unknown"
	}
	return strings.ToLower(lines[len(lines)-1])
}

func vmPower(action, name string) error {
	script := fmt.Sprintf("%s-VM -Name '%s' -ErrorAction Stop | Out-Null", action, psQuote(name))
	_, err := powerShell(script, 180*time.Second)
	return err
}

type status struct {
	Time      string `json:"time"`
	Busy      bool   `json:"busy"`
	Reason    string `json:"reason"`
	VMState   string `json:"vm_state"`
	ForceMode string `json:"force_mode,omitempty"`
}

type daemon struct {
	cfg Config
	log *fileLogger
}

func newDaemon() (*daemon, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	return &daemon{cfg: cfg, log: &fileLogger{path: cfg.LogFile}}, nil
}

func (d *daemon) writeStatus(s status) {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return
	}
	tmp := d.cfg.StatusFile + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, d.cfg.StatusFile)
}

func (d *daemon) detect() (bool, string, string) {
	force := readForceMode(d.cfg.ForceModeFile)
	if force == "busy" {
		return true, "forced busy mode", force
	}
	if force == "idle" {
		return false, "forced idle mode", force
	}
	procs, err := listProcesses()
	if err != nil {
		return false, "process scan failed: " + err.Error(), force
	}
	if busy, reason := detectGame(procs, d.cfg); busy {
		return true, reason, force
	}
	if busy, reason := detectApolloStream(procs, d.cfg); busy {
		return true, reason, force
	}
	return false, "idle", force
}

func (d *daemon) run(ctx context.Context) {
	interval := time.Duration(d.cfg.PollIntervalSeconds) * time.Second
	grace := time.Duration(d.cfg.IdleGraceSeconds) * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	d.log.printf("towerd starting: vm=%s poll=%s grace=%s", d.cfg.VMName, interval, grace)

	var idleSince time.Time
	var lastBusy *bool
	var lastReason string
	first := true

	for {
		busy, reason, force := d.detect()
		state := vmState(d.cfg.VMName)
		now := time.Now()
		if first {
			first = false
			if !busy {
				idleSince = now.Add(-grace)
			}
		}
		if busy {
			idleSince = time.Time{}
			if state == "running" {
				d.log.printf("gaming detected (%s): saving VM %s", reason, d.cfg.VMName)
				if err := vmPower("Save", d.cfg.VMName); err != nil {
					d.log.printf("save VM failed: %v", err)
					state = vmState(d.cfg.VMName)
				} else {
					d.log.printf("saved VM %s", d.cfg.VMName)
					state = "saved"
				}
			}
		} else {
			if idleSince.IsZero() {
				idleSince = now
			}
			if now.Sub(idleSince) >= grace && (state == "saved" || state == "off") {
				if err := vmPower("Start", d.cfg.VMName); err != nil {
					d.log.printf("start VM failed: %v", err)
				} else {
					d.log.printf("tower idle for %s: started VM %s", now.Sub(idleSince).Round(time.Second), d.cfg.VMName)
					state = "running"
				}
			}
		}
		if lastBusy == nil || *lastBusy != busy || (busy && lastReason != reason) {
			d.log.printf("state busy=%v reason=%q vm=%s force=%q", busy, reason, state, force)
			b := busy
			lastBusy = &b
			lastReason = reason
		}
		d.writeStatus(status{
			Time:      now.Format(time.RFC3339),
			Busy:      busy,
			Reason:    reason,
			VMState:   state,
			ForceMode: force,
		})
		select {
		case <-ctx.Done():
			d.log.printf("towerd stopping")
			return
		case <-ticker.C:
		}
	}
}

type serviceProgram struct{}

func (p *serviceProgram) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepts = svc.AcceptStop | svc.AcceptShutdown
	changes <- svc.Status{State: svc.StartPending}
	daemon, err := newDaemon()
	if err != nil {
		return false, 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		daemon.run(ctx)
		close(done)
	}()
	apiDone := make(chan struct{})
	go func() {
		daemon.startAPI(ctx)
		close(apiDone)
	}()
	changes <- svc.Status{State: svc.Running, Accepts: accepts}
	for {
		select {
		case request := <-requests:
			switch request.Cmd {
			case svc.Interrogate:
				changes <- request.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				cancel()
				<-done
				<-apiDone
				return false, 0
			}
		case <-done:
			cancel()
			<-apiDone
			return false, 0
		}
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println("towerd " + towerdVersion)
		return
	}
	isService, err := svc.IsWindowsService()
	if err == nil && isService {
		if err := svc.Run("towerd", &serviceProgram{}); err != nil {
			os.Exit(1)
		}
		return
	}
	daemon, err := newDaemon()
	if err != nil {
		fmt.Fprintln(os.Stderr, "towerd:", err)
		os.Exit(1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	apiDone := make(chan struct{})
	go func() {
		daemon.startAPI(ctx)
		close(apiDone)
	}()
	daemon.run(ctx)
	<-apiDone
}
