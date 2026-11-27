# datacat

A small terminal dashboard for nginx-style access logs, built on
[ella.to/microui](https://github.com/ella-to/microui). Point it at a local
file, or at a log on a production server over ssh. It streams the log like
`tail -F` and keeps the dashboard live: top domains, paths, IPs, errors,
latency, rising trends, plus a query language for your own tabs.

It's one static binary with no agent on the server and no database. Remote
logs are read over your existing `ssh` setup.

```sh
go install ella.to/datacat@latest

datacat demo                                     # synthetic live traffic, to look around
datacat /var/log/nginx/access.log                # local file (follows it)
datacat deploy@web1:/var/log/nginx/access.log    # remote, streamed over ssh
datacat web1:/var/log/nginx/access.log web2:/var/log/nginx/access.log   # several servers
datacat -c datacat.json                          # your own dashboard
```

See [GUIDE.md](GUIDE.md) for the full query language, every config option,
and how to set up your log format so the latency and domain widgets have data.

## Sources

| argument | what it does |
|---|---|
| `access.log`, `/var/log/nginx/access.log*` | local file or glob. `.gz` rotations load first (oldest first), then the live file is followed through rotation and truncation |
| `user@host:/path` or `ssh://user@host:2222/path` | runs `ssh host tail -n N -F /path` and reconnects with backoff. Hosts from `~/.ssh/config` work, and so do jump hosts and agents |
| `cmd:docker logs -f --tail 1000 nginx` | any command that writes log lines to stdout |

SSH runs with `BatchMode=yes` because the terminal belongs to the UI, so you
need key or agent auth. If the log is root-only, pass `-sudo` (it runs
`sudo -n tail ...`, so the user needs passwordless sudo for `tail`), or add
your user to the `adm` group.

Flags: `-n` lines to backfill per source (default: up to `max`, `-1` = all),
`-max` records kept in memory (default 500k), `-window`, `-filter`, `-format`,
`-sudo`, `-c`.

## Log format

`-format auto` (the default) detects `combined`, `common`, `vhost_combined`,
`host_combined` (`$host` first) and `datacat`. Any nginx `log_format` string also
works, so you can paste yours in as is:

```sh
datacat -format '$remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent "$http_referer" "$http_user_agent" "$http_x_forwarded_for"' access.log
```

The stock `combined` format has no domain or timing, so the per-domain and
latency widgets stay empty with it. This format adds both and is detected
automatically:

```nginx
log_format datacat '$remote_addr - $remote_user [$time_local] "$request" '
                '$status $body_bytes_sent "$http_referer" "$http_user_agent" '
                '"$host" $request_time $upstream_response_time';
access_log /var/log/nginx/access.log datacat;
```

Every variable that datacat doesn't know becomes a field with the same name, for
example `http_x_forwarded_for = 1.2.3.4`.

## Using the dashboard

| key / mouse | action |
|---|---|
| `1`–`9`, `←` `→`, `Tab` | switch tabs (`0` = Explore) |
| `/` or `f` | edit the global filter, which applies to every widget |
| click a table row | drill down: adds `field = "value"` to the filter |
| `Esc` | clear the filter, or leave a text box |
| `w` / `W` | next / previous time window (5m … 7d, all) |
| `p` or space | pause updates |
| `e` | Explore: type any query and press Enter |
| `q`, Ctrl-C | quit |

Time windows end at the newest record, not the wall clock. That way a log
from last week still shows up, and a live log behaves like "the last hour".

## Query language

```
[filter] [| filter ...] [| stage]
```

**Filters:** `status >= 500`, `status = 5xx`, `host = api.example.com`,
`path = "/api/*"` (glob), `ua ~ "(?i)bot"` (regexp; `!~` negates),
`method in (POST, PUT)`, `rt > 300ms`, `bytes > 1MB`. A bare word such as
`wp-login` searches the raw line. Combine with `and` / `or` / `not` and
parentheses. Writing `and` is optional.

**Stages:**

| stage | renders as |
|---|---|
| `count` | big number with a sparkline |
| `stats rate, p95(rt), distinct(ip)` | row of numbers |
| `top path [N]`, `count by host` | ranked table with share bars |
| `stats count, pct(status >= 500), p95(rt) by host [limit N] [asc]` | table |
| `timeseries [agg] [by field] [every 1m] [limit N]` | stacked bar chart (lines of dots for percentiles and averages) |
| `trend host [down] [N]` | values rising (or falling): second half of the window vs the first |
| `tail [N]` | latest matching lines |

**Aggregations:** `count`, `rate` (req/s), `sum(f)`, `avg(f)`, `min(f)`,
`max(f)`, `p50(f)`, `p75(f)`, `p90(f)`, `p95(f)`, `p99(f)`, `distinct(f)`,
`pct(condition)`.

**Fields:** `ip host method path path1 path2 query uri status class bytes rt
urt referer refhost ua agent bot ext proto user source hour weekday depth
line`, plus any extra `log_format` variable. `path2` cuts `/api/users/42` to
`/api/users`, which helps group noisy IDs. `agent` is a coarse browser/bot
family. `source` is the server name when you stream several.

```sh
# the same language works from the shell, for scripts and cron reports
datacat query 'status >= 500 | top path' access.log
datacat query 'stats count, pct(status >= 500), p95(rt) by source' web1:/var/log/nginx/access.log web2:/var/log/nginx/access.log
datacat query 'timeseries by class every 1h' -window 24h access.log
```

## Configuring dashboards

`datacat init > datacat.json` writes a starting point. datacat loads `./datacat.json`
when you run it with no arguments, or use `-c file`. `datacat check -c file`
validates every query. See [datacat.example.json](datacat.example.json).

```json
{
  "title": "prod",
  "window": "1h",
  "filter": "bot = no",
  "sources": [
    { "name": "web1", "type": "ssh", "host": "deploy@web1", "path": "/var/log/nginx/access.log", "backfill": 50000 },
    { "name": "local", "type": "file", "path": "./access.log" },
    { "name": "docker", "type": "command", "command": "docker logs -f --tail 1000 nginx" }
  ],
  "tabs": [
    { "name": "Overview", "rows": [
      { "height": 7, "widgets": [
        { "title": "Requests", "query": "count" },
        { "title": "5xx rate", "query": "stats pct(status >= 500)" }
      ]},
      { "widgets": [
        { "title": "Traffic by domain", "query": "timeseries by host", "width": 2 },
        { "title": "Rising paths", "query": "trend path2" },
        { "title": "Errors today", "query": "status >= 500 | top path", "window": "24h" }
      ]}
    ]}
  ]
}
```

- **Row `height`** is in terminal rows. Rows without one share the leftover
  space.
- **Widget `width`** is relative within its row. A row holds at most 16
  widgets.
- **Widget `window`** overrides the dashboard's time window for that widget.
- **Widget `unit`** (`bytes`, `seconds`, `percent`) formats values. It's
  inferred for `bytes`, `rt`, `urt`, `pct` and `rate`.
- **Source fields:** `type` (`file`, `ssh`, `command`), `path`, `host`,
  `port`, `ssh_args`, `sudo`, `command` (for ssh this replaces the remote
  `tail`), `backfill` (`-1` = everything), `follow` and a per-source
  `format`.
- **Top-level fields:** `format`, `window`, `refresh`, `max_records`,
  `backfill`, `filter`.

Omit `tabs` to get the built-in dashboard: Overview, Traffic, Errors,
Clients, Performance.

## How it works

Each source runs on its own goroutine and parses lines into a bounded
in-memory ring (`max_records`). Fields are substrings of the original line,
so each record costs about one allocation. A worker recomputes only the
visible tab, and only when the data, the window, the filter or a chart's
width changes. The microui frame loop only draws the latest results. A full
pass over the default tab with 500k records takes about 190 ms on a laptop,
and it never blocks the UI.
