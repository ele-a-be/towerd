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
