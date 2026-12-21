# towerd

Windows service for the ele-a-be tower (`r4tchet`). It keeps the Hyper-V worker
VM (`tower-worker`) running while the tower is free and saves it as soon as a
game or an Apollo/Moonlight stream is active, so gaming keeps the full machine.

## Behaviour

- Every `poll_interval_seconds` (default 5 s) it scans processes and checks for:
  - any process whose image path starts with `game_path_prefixes`
    (`E:\GAMES\`, `C:\Riot Games\`) and is not in `game_exclude_names`;
  - an established TCP connection owned by `sunshine.exe` (Apollo stream).
- Manual override: write `busy` or `idle` to
  `C:\ProgramData\towerd\force-mode.txt` (delete the file to return to automatic
  detection). This is the hook the Hub will use for a "Gaming mode" toggle.
- When busy: `Save-VM -Name tower-worker` (state and RAM are released).
- When idle for `idle_grace_seconds` (default 75 s): `Start-VM` (resumes the
  saved VM).
- Writes `C:\ProgramData\towerd\status.json` and rotates `towerd.log` at 5 MiB.
- Config: `C:\ProgramData\towerd\config.json` (created with defaults on first
  start).

## Install on `r4tchet` (elevated PowerShell)

```powershell
New-Item -ItemType Directory -Force 'C:\ProgramData\towerd' | Out-Null
# copy towerd.exe into C:\ProgramData\towerd\
sc.exe create towerd binPath= "C:\ProgramData\towerd\towerd.exe" start= auto
sc.exe description towerd "ele-a-be tower gaming/VM coordinator"
sc.exe start towerd
Get-Content 'C:\ProgramData\towerd\status.json'
```

Console/debug run: `C:\ProgramData\towerd\towerd.exe` (Ctrl+C to stop).

## Build (from Linux)

```sh
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o towerd.exe .
```

## Ops API (0.2.0)

`towerd` also serves an authenticated HTTP API on `api_listen` (default
`0.0.0.0:47991`) with a bearer token read from `api_token_file`
(`C:\ProgramData\towerd\api-token`). Endpoints:

- `GET /healthz` (unauthenticated): service health and version.
- `GET /api/status`: current busy/reason/VM state/force mode.
- `GET /api/metrics`: status, `nvidia-smi` GPU metrics, relevant processes,
  Apollo service state and active stream detection.
- `POST /api/apollo/restart`: restart `apollo_service`.
- `POST /api/config/apply`: atomically apply allowlisted Apollo config files
  (`sunshine.conf`, `apps.json`) and ops scripts (`ops/*.ps1`) with timestamped
  backups; optionally restart Apollo.
- `POST /api/ops/run`: run an allowlisted script from `ops_dir` with separate
  arguments and a timeout (no shell interpolation).
- `POST /api/tower/force-mode`: set `busy`, `idle` or `auto`.
- `POST /api/admin/update`: download a pinned `ele-a-be/towerd` release asset,
  verify its SHA-256 and self-update via a detached PowerShell helper.

Config additions (defaults): `api_listen`, `api_token_file`,
`apollo_config_dir`, `apollo_service`, `ops_dir`, `backup_dir`.
