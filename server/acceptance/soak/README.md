# M6.5 Long-Running Soak

This directory contains the stdlib-only soak tooling for the MovieClaw Go server.

* `prepare_soak.py` — copies a seeded SQLite database into a disposable data
  directory, writes known acceptance admin/member credentials, seeds a
  transcode worker token and an Android push-stream token, and generates tiny
  real H.264/AAC media for a dedicated soak library.
* `soak_driver.py` — runs the concurrent workload, SSE/plugin/worker/transcode
  abnormal-path probes, samples the main process and cgroup, and writes
  `soak_report.json` + `samples.jsonl`.
* `fixtures/` — signed WASM plugin packages (`soak_echo.mcwasm`,
  `soak_fail.mcwasm`, `soak_loop.mcwasm`) built from the pluginhost test
  fixtures, plus the soak-only Ed25519 public key (`soak_pubkey.b64`). The
  signing seed (`soak_signing_seed.hex`) is committed only so the fixtures can
  be regenerated; never use it for real plugins.

## Disposable NAS setup (example)

Never point these tools at production data or the production `movieclaw-go`
container. Use a dedicated directory, container, port and pprof port.

```bash
# On the NAS host (example paths)
BASE=/volume1/docker/movieclaw-soak
SEED=/volume1/docker/movieclaw-go/perf/seed-ready.db
mkdir -p "$BASE/data" "$BASE/media" "$BASE/out"

# Build the Linux binary locally first:
#   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /tmp/movieclaw-linux-amd64 ./cmd/movieclaw
ssh mario@192.168.0.100 'cat > /volume1/docker/movieclaw-soak/movieclaw-amd64' \
  < /tmp/movieclaw-linux-amd64
tar -C server/acceptance -cf - soak | \
  ssh mario@192.168.0.100 'tar -C /volume1/docker/movieclaw-soak -xf -'


# On the NAS:
python3 "$BASE/soak/prepare_soak.py" \
  --data-dir "$BASE/data" \
  --media-dir "$BASE/media" \
  --seed-db "$SEED" \
  --secret-key-source /volume1/docker/movieclaw-go/perf/go/data/.secret_key \
  --reset --force-media

# Start the fake upstream on the host (container reaches it through
# host.docker.internal with --add-host).
nohup python3 "$BASE/soak/../fake_upstream.py" --host 0.0.0.0 --port 18080 \
  --log "$BASE/out/upstream.jsonl" --quiet >/dev/null 2>&1 &

docker run -d --name movieclaw-soak \
  --add-host=host.docker.internal:host-gateway \
  -p 7303:3000 -p 127.0.0.1:6063:6060 \
  -v "$BASE/data:/app/data" \
  -v "$BASE/media:/media" \
  -v "$BASE/movieclaw-amd64:/app/bin/movieclaw:ro" \
  -e TZ=Asia/Shanghai \
  -e TMDB_API_KEY=soak-key \
  -e TMDB_API_BASE_URL=http://host.docker.internal:18080/3 \
  -e TMDB_IMAGE_BASE_URL=http://host.docker.internal:18080/t/p \
  -e UPDATE_MANIFEST_PUBKEY="$(cat "$BASE/soak/fixtures/soak_pubkey.b64")" \
  -e MOVIECLAW_PPROF_ADDR=:6060 \
  -e MOVIECLAW_WASM_EVENT_TIMEOUT_MS=1000 \
  ymstu/movieclaw:v1.0.0
```

The published image's entrypoint starts nginx and `/app/bin/movieclaw`; the
bind-mounted binary overrides the image binary without changing the image.

## Run

```bash
python3 "$BASE/soak/soak_driver.py" \
  --base-url http://127.0.0.1:7303 \
  --container movieclaw-soak \
  --data-dir "$BASE/data" \
  --media-dir "$BASE/media" \
  --output-dir "$BASE/out" \
  --pprof-url http://127.0.0.1:6063 \
  --duration 1800 \
  --sample-interval 10 \
  --warmup-seconds 120 \
  --fake-upstream-port 18080 \
  --no-spawn-upstream \
  --upstream-log "$BASE/out/upstream.jsonl"
```

`soak_driver.py` exits non-zero when any gate fails. Gates cover RSS
stability/peak, goroutine and fd stabilization, zero orphan
ffmpeg/ffprobe/seconv children after sessions settle, bounded SQLite WAL and
transcode/cache directories, health/instance stability, workload error rate,
and all abnormal-path checks (SSE heartbeats/framing, local cancel reclamation,
plugin dead-letter/timeout/replay/disable, worker heartbeat/stop/disconnect).

The SSE 1-hour connection cap and the torrent-search idle heartbeat are
covered by Go unit tests; the live soak verifies framing, initial events and
the jobs/push heartbeats within the run window.

## Workload

Concurrent loops exercise:

* default-dataset read paths as admin and member (libraries, items, detail,
  facets, item index, playback item, library search),
* soak-library scan/organize/metadata refresh and item metadata refresh against
  the fake TMDB upstream,
* subscription create/search-now/delete and fake qBittorrent
  verification/tasks,
* local software transcode sessions (playlist/ping/stop and fast cancel),
* remote transcode worker WebSocket dispatch/heartbeat/stop and abrupt
  disconnect failure detection,
* signed WASM plugin upload/approve/settings/logs/events/dead-letter/replay and
  enable/disable churn, plus periodic plugin/builtin scheduler tasks,
* jobs/push/search SSE probes.

The sampler records main-process VmRSS/VmHWM/threads, fd count, child
processes, cgroup memory/CPU, SQLite DB/WAL/SHM sizes and cache/transcode
directory sizes.
