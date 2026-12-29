# datacat guide

This guide covers five things in depth:

1. [Getting the data in](#1-getting-the-data-in): sources, log formats, and why
   latency or domain widgets can be empty.
2. [The query language](#2-the-query-language): filters, stages,
   aggregations and fields, with many examples.
3. [The config file](#3-the-config-file-datacatjson): every option in
   `datacat.json`, with complete examples.
4. [IP locations](#4-ip-locations): country, city and network fields from
   a free lookup service.
5. [Using an LLM](#5-using-an-llm): the text report and the MCP server.

The [README](README.md) has the short version.

---

## 1. Getting the data in

datacat can only show what is in your log lines. Every widget is computed
from these fields of a parsed line:

| field | nginx variable | in stock `combined`? |
|---|---|---|
| `ip` | `$remote_addr` | yes |
| `user` | `$remote_user` | yes |
| time | `$time_local`, `$time_iso8601` or `$msec` | yes |
| `method`, `path`, `query`, `proto` | `$request` (or `$request_method`, `$request_uri`, `$uri`, `$args`, `$server_protocol`) | yes |
| `status` | `$status` | yes |
| `bytes` | `$body_bytes_sent` or `$bytes_sent` | yes |
| `referer` | `$http_referer` | yes |
| `ua` | `$http_user_agent` | yes |
| `host` | `$host`, `$http_host` or `$server_name` | **no** |
| `rt` | `$request_time` | **no** |
| `urt` | `$upstream_response_time` | **no** |

### Why the latency widgets have no data

nginx's default `combined` format looks like this:

```
203.0.113.7 - - [27/Nov/2026:10:00:01 +0000] "GET /api/users HTTP/1.1" 200 512 "-" "Mozilla/5.0 ..."
```

It has no timing in it. The Performance tab (`p50/p95/p99 latency`,
`Slow > 1s`, `p95 latency over time`, ...) is built on the `rt` field, which
comes from `$request_time`, so there is nothing to compute. The same goes
for `host` and the per-domain widgets ("Top domains", "Requests by domain").

**Yes, you need to add the variables to your access log.** nginx doesn't
log them by default, and datacat can't recover them afterwards.

When a field is missing, aggregations over it show `0` (a stat tile) or
draw nothing (a chart). If your latency panels read `0`, check the format
first.

### The fix: log in the `datacat` format

Add this to the `http { }` block of your nginx config (for example
`/etc/nginx/nginx.conf`, or a file in `/etc/nginx/conf.d/`):

```nginx
log_format datacat '$remote_addr - $remote_user [$time_local] "$request" '
                   '$status $body_bytes_sent "$http_referer" "$http_user_agent" '
                   '"$host" $request_time $upstream_response_time';
```

Then point your `access_log` lines at it, either in `http { }` or in each
`server { }`:

```nginx
access_log /var/log/nginx/access.log datacat;
```

Check the config and reload:

```sh
sudo nginx -t && sudo systemctl reload nginx     # or: sudo nginx -s reload
```

New lines now look like this. It's `combined` plus three fields at the end:

```
203.0.113.7 - - [27/Nov/2026:10:00:02 +0000] "GET /api/users HTTP/1.1" 200 512 "-" "Mozilla/5.0 ..." "api.example.com" 0.120 0.118
203.0.113.7 - - [27/Nov/2026:10:00:03 +0000] "GET /app.js HTTP/1.1" 200 9120 "-" "Mozilla/5.0 ..." "example.com" 0.002 -
```

- `$request_time` (`rt`) is the total time nginx spent on the request, in
  seconds with millisecond resolution. That includes sending the response to
  a slow client.
- `$upstream_response_time` (`urt`) is the time the backend took (with
  `proxy_pass`, `fastcgi_pass`, ...). It's `-` for requests nginx served
  itself, such as static files. Those lines simply have no `urt`. When nginx
  tried several upstreams (`0.010, 0.004` or `0.010 : 0.2`), datacat uses the
  first number.
- `rt` minus `urt` is roughly network and client time. If `rt` is high but
  `urt` is low, the slow part is the client's connection, not your app.

datacat detects this format automatically, so you don't need any flags.

### Watch out: logs that mix old and new lines

Right after you change the format, your log file holds old `combined` lines
followed by new `datacat` lines. Auto-detection settles on **the first
format that matches exactly**, which is `combined` from the old lines. It
then reads the new lines as `combined` too and drops the trailing fields. So
even new requests show no latency.

Pick one of these:

```sh
# 1. name the format explicitly. Old lines are skipped and counted as unparsed
datacat -format datacat /var/log/nginx/access.log

# 2. or rotate, so the live file starts clean
sudo logrotate -f /etc/logrotate.d/nginx
```

In a config file, option 1 is `"format": "datacat"`, either at the top level
or on one source.

You can see this happen with the `query` command:

```sh
$ datacat query 'stats count, p95(rt)' mixed.log          # auto: locked onto combined
     count  4
   p95(rt)  0
$ datacat query -format datacat 'stats count, p95(rt)' mixed.log
mixed.log: 2 lines did not parse (format "datacat"), e.g.
  1.2.3.4 - - [27/Nov/2026:10:00:01 +0000] "GET /a HTTP/1.1" 200 512 "-" "Mozilla/5.0"
     count  2
   p95(rt)  120ms
```

### Using your own log_format

If you already have a custom format, you don't have to switch. Add
`$request_time` (and `$host`, `$upstream_response_time`) to it and give
datacat **the same format string**. datacat understands nginx `log_format`
syntax, so you can paste it as is. Join the quoted pieces from nginx.conf
into one string:

```nginx
log_format main '$remote_addr - $remote_user [$time_local] "$request" '
                '$status $body_bytes_sent "$http_referer" "$http_user_agent" '
                '"$http_x_forwarded_for" $request_time';
```

```sh
datacat -format '$remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent "$http_referer" "$http_user_agent" "$http_x_forwarded_for" $request_time' access.log
```

Only the five presets are auto-detected (`datacat`, `vhost_combined`,
`host_combined`, `combined`, `common`). A custom format such as "`combined` plus
`$request_time` at the end" is not one of them. With `-format auto` it gets
read as plain `combined` and the extra fields are ignored. **Custom formats
always need `-format` or `"format"`.**

Rules for format strings:

- Any `$variable` datacat doesn't know becomes a field with the same name.
  `$http_x_forwarded_for` becomes `http_x_forwarded_for`,
  `$upstream_cache_status` becomes `upstream_cache_status`.
- Two variables need some literal text between them (a space, a quote, ...).
  `$status$bytes_sent` is rejected.
- A variable takes everything up to the next piece of literal text. Put
  quotes around values that can contain spaces (`"$http_user_agent"`,
  `"$host"`).
- `${var}` works the same as `$var`.

### More useful variables

Each one becomes a queryable field. Numeric ones can be aggregated (`p95(...)`,
`avg(...)`, `sum(...)`), because datacat parses them as numbers when you
aggregate.

```nginx
log_format datacat_full '$remote_addr - $remote_user [$time_local] "$request" '
                        '$status $body_bytes_sent "$http_referer" "$http_user_agent" '
                        '"$host" $request_time $upstream_response_time '
                        '"$http_x_forwarded_for" $upstream_connect_time $upstream_header_time '
                        '$upstream_cache_status $request_length $ssl_protocol "$upstream_addr" $request_id';
```

```sh
datacat -format '$remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent "$http_referer" "$http_user_agent" "$host" $request_time $upstream_response_time "$http_x_forwarded_for" $upstream_connect_time $upstream_header_time $upstream_cache_status $request_length $ssl_protocol "$upstream_addr" $request_id' /var/log/nginx/access.log
```

| variable | what you can ask |
|---|---|
| `$http_x_forwarded_for` | real client IPs behind a load balancer or CDN: `top http_x_forwarded_for` |
| `$upstream_connect_time` | slow connects to backends: `stats p95(upstream_connect_time) by upstream_addr` |
| `$upstream_header_time` | time to first byte from the backend: `timeseries p95(upstream_header_time)` |
| `$upstream_cache_status` | cache hit ratio: `stats pct(upstream_cache_status = HIT)`, `top upstream_cache_status` |
| `$request_length` | big uploads: `stats max(request_length), p95(request_length) by path2` |
| `$ssl_protocol` | old TLS clients: `top ssl_protocol` |
| `$upstream_addr` | which backend: `stats count, p95(urt) by upstream_addr` |
| `$request_id` | find one request: `request_id = 3f9a...` |
| `$msec` | sub-second timestamps: use it in place of `[$time_local]` |

Behind a load balancer, `$remote_addr` is the balancer's address. Either log
`$http_x_forwarded_for` as above, or set up nginx's `real_ip` module
(`set_real_ip_from` plus `real_ip_header X-Forwarded-For`) so that
`$remote_addr` holds the real client.

### Other servers

datacat reads any line format you can describe with `$name` placeholders.
The common ones:

- **Apache:** `%h %l %u %t "%r" %>s %b "%{Referer}i" "%{User-Agent}i"` is
  `combined`. Apache's `%D` is in microseconds, so it doesn't map onto `rt`.
  Log it as an extra field and aggregate that: for example
  `LogFormat "%h %l %u %t \"%r\" %>s %b \"%{Referer}i\" \"%{User-Agent}i\" \"%{Host}i\" %D" timed`
  with `-format '$remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent "$http_referer" "$http_user_agent" "$host" $duration_us'`,
  then `stats p95(duration_us)` (in µs).
- **Docker / Kubernetes ingress-nginx:** the controller's default
  `log-format-upstream` already includes `$request_time` and
  `$upstream_response_time`. Copy it from your ConfigMap into `-format`, and
  stream it with `cmd:kubectl logs -f -n ingress-nginx deploy/ingress-nginx-controller`.

### Checking that parsing works

- The footer shows each source as `● name streaming 12.3k`. If it says
  `(N unparsed)`, some lines didn't match the format.
- `datacat query` prints a few unparsed lines and the format it used:

  ```sh
  datacat query 'stats count, p95(rt), avg(urt), distinct(host)' /var/log/nginx/access.log
  ```

  If `p95(rt)` is `0` and `distinct(host)` is `0`, the fields aren't being
  parsed.
- `datacat query 'tail 5' access.log` shows the lines datacat actually
  read.

### Sources

| argument | what it does |
|---|---|
| `access.log`, `/var/log/nginx/access.log*` | local file or glob. `.gz` rotations load first (oldest first), then the live file is followed through rotation and truncation |
| `user@host:/path` or `ssh://user@host:2222/path` | runs `ssh host tail -n N -F /path` and reconnects with backoff. Hosts from `~/.ssh/config` work, and so do jump hosts and agents |
| `cmd:docker logs -f --tail 1000 nginx` | any command that writes log lines to stdout |

SSH runs with `BatchMode=yes` because the terminal belongs to the UI, so you
need key or agent auth. If the log is root-only, pass `-sudo` (it runs
`sudo -n tail ...`, so the user needs passwordless sudo for `tail`), or add
your user to the `adm` group.

Pass several sources to merge them into one dashboard; the `source` field
tells them apart (`stats count, p95(rt) by source`).

Flags: `-n` lines to backfill per source (default: up to `max`, `-1` = all),
`-max` records kept in memory (default 500k), `-window`, `-filter`, `-format`,
`-sudo`, `-geo`, `-c`.

Time windows end at the newest record, not the wall clock. That way a log
from last week still shows up, and a live log behaves like "the last hour".

---

## 2. The query language

Every widget, the global filter, the Explore tab and `datacat query` all use
the same small language:

```
[filter] [| filter ...] [| stage]
```

A query is some **filters**, which pick the requests, then at most one
**stage**, which decides what to compute and how it's drawn. With no stage,
you get the matching log lines (`tail`). Pipes between filters are optional
and mean "and". The stage can follow a filter with or without a pipe:

```
status >= 500 | top path
status >= 500 top path               # same thing
host = api.example.com | method = POST | stats p95(rt) by path2
```

### Filters

| syntax | meaning |
|---|---|
| `status = 404` | equals (`==` also works) |
| `status != 200` | not equal |
| `status >= 500`, `<`, `<=`, `>` | numeric comparison on numeric fields |
| `status = 5xx` | status class shorthand (`1xx` … `5xx`, `=` and `!=` only) |
| `host = api.example.com` | exact text match. Quote values with spaces or odd characters |
| `path = "/api/*"` | glob: `*` matches anything, including `/` |
| `path != "*.php"` | negated glob |
| `ua ~ "(?i)bot\|crawl"` | regular expression ([Go syntax](https://pkg.go.dev/regexp/syntax)), matched anywhere in the value |
| `path !~ "^/static/"` | regexp doesn't match |
| `method in (POST, PUT, DELETE)` | one of a set |
| `status in (500, 502, 5xx)` | sets work on numbers and classes too |
| `rt > 500ms`, `rt >= 2s`, `rt > 0.5` | durations are converted to seconds |
| `bytes > 1MB`, `bytes < 512KB` | `KB`/`MB`/`GB` are binary (1024), `k`/`m` are ×1000 |
| `wp-login` | bare word: the raw line contains it |
| `"connect() failed"` | quoted text: the raw line contains it |
| `*` | matches everything |
| `a and b`, `a b` | both (`and` is optional) |
| `a or b` | either |
| `not a`, `!a` | negation |
| `( ... )` | grouping |

Notes:

- Field names are case-insensitive. Values are case-sensitive. For
  case-insensitive text, use `~ "(?i)..."`.
- A numeric comparison only matches lines that have the field. `rt > 1s`
  skips lines without `rt`, and so does `rt <= 1s`.
- Text comparisons with `<`/`>` compare strings, for example
  `path > "/m"`.
- Use single or double quotes. A backslash escapes the quote character
  inside (`"say \"hi\""`).
- `and` binds tighter than `or`: `a or b and c` means `a or (b and c)`.

Examples:

```
status >= 500
status = 4xx and status != 404
host = api.example.com path = "/v1/*" method in (POST, PUT, PATCH)
not bot = yes                                # same as: bot = no
(status >= 500 or rt > 2s) and path2 = /api/orders
path ~ "(?i)(wp-|\.env|\.git|phpmyadmin)"    # scanner probes
ua ~ "(?i)(gptbot|claudebot|ccbot)"
refhost != "" refhost !~ "example\.com$"     # external referrers
ip = "10.*"                                  # private range, by glob
bytes > 10MB ext in (mp4, zip, iso)
hour >= 22 or hour < 6                       # night traffic
```

### Stages

The stage decides the widget's type:

| stage | widget |
|---|---|
| *(none)* or `tail [N]` | log lines, newest first (default 200) |
| `count` | big number with a sparkline |
| `stats agg, agg, ...` | big number (one agg) or a row of numbers |
| `top field [N]` | table with share bars (default 10 rows) |
| `count by field`, `stats ... by field` | table |
| `timeseries [agg] [by field] [every D] [limit N]` | chart |
| `trend field [down] [N]` | rising or falling values |

#### `tail [N]`

The latest N matching lines.

```
status >= 500 | tail 50
rt > 2s | tail
```

#### `count`

```
count
status = 5xx | count
path = "/checkout*" | count
```

`count by host` is the same as `top host`.

#### `top field [N]`

The most frequent values of a field, with each value's count and share.

```
top path
top ip 25
status = 404 | top path 20
bot = yes | top agent
refhost != "" | top refhost
```

#### `stats agg, ... [by field] [limit N] [asc]`

One or more aggregations, either overall (stat tiles) or per value of a field
(a table sorted by the first column, highest first, or lowest first with
`asc`). The default limit is 10.

```
stats rate
stats p50(rt), p95(rt), p99(rt)
stats count, pct(status >= 500), p95(rt) by host
stats p95(rt), count by path2 limit 20
stats sum(bytes), count by ip limit 15
stats count by path2 asc limit 5                       # least used endpoints
stats distinct(ip) by host
stats avg(urt), max(urt), count by upstream_addr       # needs $upstream_addr
```

#### `timeseries [agg] [by field] [every D] [limit N]`

A chart over time. The aggregation defaults to `count`. `count`, `sum` and
`rate` draw stacked bars. Averages, percentiles, min/max and `pct` draw lines
of dots, because stacking them would be meaningless.

- `by field` makes one series per value. Only the top `limit` series are kept
  (default 5), and the rest are dropped.
- `every 1m` fixes the bucket size. Without it, the bucket follows the
  chart's width and the window (1s, 2s, 5s, … 1h, … 1d).

```
timeseries
timeseries by class
timeseries by host limit 6
timeseries p95(rt)
timeseries p95(rt) by host limit 4
timeseries pct(status >= 500)
timeseries sum(bytes) every 5m
status >= 400 | timeseries by status limit 6
host = api.example.com | timeseries rate by method
```

Click and drag across any chart to zoom every widget to that time range.
Press `z` or `Esc`, or click the `⌕ … ×` chip, to go back.

#### `trend field [down] [N]`

Compares the second half of the window with the first half and lists the
values that grew the most, or shrank the most with `down`. New values show
`new`. It's good for spotting what changed: a path that suddenly gets traffic,
an IP that started hammering, a domain that went quiet.

```
trend host
trend path2
trend ip 20
trend path2 down
status >= 500 | trend path
```

### Aggregations

| aggregation | meaning |
|---|---|
| `count` | number of matching requests |
| `rate` | requests per second over the window (or the bucket, in a chart) |
| `sum(f)` | total, such as `sum(bytes)` |
| `avg(f)`, `min(f)`, `max(f)` | mean, minimum and maximum |
| `p50(f)` `p75(f)` `p90(f)` `p95(f)` `p99(f)` `p999(f)` | percentiles |
| `distinct(f)` | number of different values, such as `distinct(ip)` |
| `pct(condition)` | share of requests matching a filter, in %: `pct(status >= 500)`, `pct(rt > 1s)`, `pct(bot = yes)` |

Numeric aggregations skip lines where the field is missing. So `avg(urt)`
averages only proxied requests, which is usually what you want.

Aggregations work on extra fields from your log format too. Their values are
parsed as numbers, and lines with `-` are skipped:
`p95(upstream_header_time)`, `sum(request_length)`.

### Fields

| field | meaning |
|---|---|
| `ip` | client address (`$remote_addr`) |
| `user` | `$remote_user` |
| `method` | GET, POST, ... |
| `path` | request path without the query string |
| `path1` | first path segment: `/api/users/7` becomes `/api` |
| `path2` | first two segments: `/api/users/7` becomes `/api/users` (groups away IDs) |
| `depth` | number of path segments |
| `ext` | file extension, lower-case: `php`, `js`, ... (empty when there is none) |
| `query` | query string, without the `?` |
| `uri` | path plus `?query` |
| `proto` | `HTTP/1.1`, `HTTP/2.0` |
| `status` | status code (number) |
| `class` | `2xx`, `3xx`, `4xx`, `5xx` |
| `bytes` | response body size (number) |
| `rt` | request time in seconds (number, needs `$request_time`) |
| `urt` | upstream time in seconds (number, needs `$upstream_response_time`) |
| `host` | domain (needs `$host`, `$http_host` or `$server_name`) |
| `referer` | full referer |
| `refhost` | referer's domain, empty when there is none |
| `ua` | full user agent |
| `agent` | browser family: `chrome`, `firefox`, `safari`, `edge`, `opera`, `curl`, `wget`, `googlebot`, `bingbot`, `ai-crawler`, `bot`, `other`, `(none)` |
| `bot` | `yes` / `no`. An empty user agent counts as a bot |
| `hour` | hour of day 0–23, local time (number) |
| `weekday` | 0 = Sunday … 6 (number) |
| `source` | name of the source (handy when streaming several servers) |
| `line` | the raw log line |
| `country` `cc` `region` `city` `org` `asn` | client location and network, when [geo lookups](#4-ip-locations) are on |
| *anything else* | an extra `log_format` variable of that name |

### Units

Values are formatted automatically: `rt`/`urt` as `120ms` or `1.52s`,
`bytes` as `1.2MB`, `pct` as `%`, and `rate` with two decimals. A widget's `"unit"`
(`bytes`, `seconds`, `percent`) overrides this for extra fields. For
example, `"unit": "seconds"` on `p95(upstream_header_time)`.

### Recipes

```
# Is the site healthy right now?
stats rate, pct(status >= 500), p95(rt)

# Which endpoints are slow, and are they slow because of the backend?
stats p95(rt), p95(urt), count by path2 limit 20

# Slow requests that aren't the client's fault
urt > 1s | top path2

# Errors per backend
status >= 500 | stats count by upstream_addr

# Who is scraping me?
bot = yes | stats count, sum(bytes), distinct(path) by ip limit 20

# Login brute force
path = /login method = POST status in (401, 403) | top ip

# Hot-linked bandwidth
refhost != "" refhost !~ "example\.com$" | stats sum(bytes) by refhost

# What changed in the last hour?
trend path2          (with the window set to 1h)
status >= 500 | trend path

# Cache effectiveness, needs $upstream_cache_status
stats pct(upstream_cache_status = HIT) by host
```

From the shell:

```sh
datacat query 'stats count, pct(status >= 500), p95(rt) by host' /var/log/nginx/access.log
datacat query -window 24h 'timeseries by class every 1h' /var/log/nginx/access.log*
datacat query -follow 'stats rate, p95(rt)' web1:/var/log/nginx/access.log    # re-print live
```

---

## 3. The config file (`datacat.json`)

Run `datacat init > datacat.json` to get a starting point (it contains the
built-in dashboard). datacat loads `./datacat.json` when you run it with no
arguments. Otherwise pass `-c file`. Run `datacat check -c file` to validate
it: it reports every invalid query with its tab and widget. Unknown keys are
errors, so typos don't fail silently.

### Top level

```json
{
  "title": "prod",
  "format": "auto",
  "window": "1h",
  "refresh": "2s",
  "max_records": 500000,
  "backfill": 100000,
  "filter": "bot = no",
  "sources": [ ... ],
  "tabs": [ ... ]
}
```

| key | default | meaning |
|---|---|---|
| `title` | `datacat` | shown at the top left |
| `format` | `auto` | log format for all sources: `auto`, a preset (`datacat`, `combined`, `common`, `vhost_combined`, `host_combined`) or an nginx `log_format` string |
| `window` | `1h` | initial time window: any duration (`30m`, `2h`, `3d`, `1w`) or `all`. The `w` key cycles through 5m 15m 1h 6h 24h 7d all |
| `refresh` | `2s` | how often widgets recompute while data arrives |
| `max_records` | `500000` | records kept in memory. When it's full, the oldest are dropped |
| `backfill` | `max_records` | existing lines loaded per source before following. `-1` loads everything |
| `filter` | | initial global filter, applied to every widget (editable with `/`) |
| `sources` | | where logs come from. Command-line sources replace this list |
| `tabs` | built-in | your dashboard. Leave it out for Overview / Traffic / Errors / Clients / Performance |

Command-line flags (`-format`, `-window`, `-filter`, `-n`, `-max`, `-sudo`)
override the file.

Time windows end at the **newest record**, not the wall clock. A log from
last week still shows up, and a live log behaves like "the last hour".

### Sources

```json
"sources": [
  { "name": "web1",   "type": "ssh",     "host": "deploy@web1.example.com", "path": "/var/log/nginx/access.log", "backfill": 50000 },
  { "name": "web2",   "type": "ssh",     "host": "web2", "port": 2222, "ssh_args": ["-i", "~/.ssh/prod"], "path": "/var/log/nginx/access.log", "sudo": true },
  { "name": "legacy", "type": "file",    "path": "./logs/old-access.log*", "format": "combined", "follow": false },
  { "name": "docker", "type": "command", "command": "docker logs -f --tail 1000 nginx 2>/dev/null" }
]
```

| key | applies to | meaning |
|---|---|---|
| `name` | all | label in the footer and the `source` field |
| `type` | all | `file`, `ssh` or `command` |
| `path` | file, ssh | file or glob. `.gz` rotations load first (oldest first), then the live file is followed through rotation |
| `host` | ssh | `[user@]host`. `~/.ssh/config` aliases, jump hosts and agents all work |
| `port` | ssh | ssh port |
| `ssh_args` | ssh | extra ssh flags |
| `sudo` | ssh | read the file with `sudo -n` (needs passwordless sudo for `tail`) |
| `command` | command, ssh | `command`: run with `sh -c` locally. `ssh`: run on the remote host in place of `tail` |
| `backfill` | all | lines to load first (`-1` = all). Defaults to the top-level `backfill` |
| `follow` | all | keep reading new lines (default `true`) |
| `format` | all | per-source format. Useful when servers log differently |

Per-source `format` is how you mix servers mid-migration:

```json
"sources": [
  { "name": "new", "type": "ssh", "host": "web1", "path": "/var/log/nginx/access.log", "format": "datacat" },
  { "name": "old", "type": "ssh", "host": "web2", "path": "/var/log/nginx/access.log", "format": "combined" }
]
```

### Tabs, rows and widgets

A tab is a list of rows, and a row is a list of widgets side by side.

```json
"tabs": [
  {
    "name": "Overview",
    "rows": [
      { "height": 7, "widgets": [
        { "title": "Requests", "query": "count" },
        { "title": "p95", "query": "stats p95(rt)" }
      ]},
      { "widgets": [
        { "title": "Traffic by domain", "query": "timeseries by host limit 6", "width": 2 },
        { "title": "Rising paths", "query": "trend path2" }
      ]}
    ]
  }
]
```

| key | meaning |
|---|---|
| row `height` | height in terminal rows. Rows without one share the leftover space equally. `7` fits a big-number stat tile |
| row `widgets` | at most 16 per row |
| widget `title` | panel title |
| widget `query` | any query. The stage picks the widget type (see [Stages](#stages)) |
| widget `width` | relative width in its row (default `1`). A `2` is twice as wide as a `1` |
| widget `window` | fixed window for this widget (`24h`, `all`, ...), ignoring the `w` key. A drag-zoom still applies |
| widget `unit` | `bytes`, `seconds` or `percent`, for extra fields that datacat can't infer |

The global filter (`/`) is added to every widget's own filter. Clicking a
table row narrows the global filter to that value.

Tabs are numbered `1`–`9` in order, and `0` is always the built-in Explore
tab.

### A complete example

A dashboard for two web servers behind a load balancer, logging in
`datacat_full` from [More useful variables](#more-useful-variables):

```json
{
  "title": "shop prod",
  "format": "$remote_addr - $remote_user [$time_local] \"$request\" $status $body_bytes_sent \"$http_referer\" \"$http_user_agent\" \"$host\" $request_time $upstream_response_time \"$http_x_forwarded_for\" $upstream_connect_time $upstream_header_time $upstream_cache_status $request_length $ssl_protocol \"$upstream_addr\" $request_id",
  "window": "1h",
  "filter": "bot = no",
  "sources": [
    { "name": "web1", "type": "ssh", "host": "deploy@web1", "path": "/var/log/nginx/access.log", "backfill": 100000 },
    { "name": "web2", "type": "ssh", "host": "deploy@web2", "path": "/var/log/nginx/access.log", "backfill": 100000 }
  ],
  "tabs": [
    {
      "name": "Health",
      "rows": [
        { "height": 7, "widgets": [
          { "title": "Req/s", "query": "stats rate" },
          { "title": "5xx", "query": "stats pct(status >= 500)" },
          { "title": "p95 latency", "query": "stats p95(rt)" },
          { "title": "p95 backend", "query": "stats p95(urt)" },
          { "title": "Cache hits", "query": "stats pct(upstream_cache_status = HIT)" }
        ]},
        { "widgets": [
          { "title": "Requests by status", "query": "timeseries by class", "width": 2 },
          { "title": "Servers", "query": "stats count, pct(status >= 500), p95(rt) by source" }
        ]},
        { "widgets": [
          { "title": "p95 latency by domain", "query": "timeseries p95(rt) by host limit 4", "width": 2 },
          { "title": "Error rate", "query": "timeseries pct(status >= 500)" }
        ]}
      ]
    },
    {
      "name": "Latency",
      "rows": [
        { "height": 7, "widgets": [
          { "title": "p50", "query": "stats p50(rt)" },
          { "title": "p99", "query": "stats p99(rt)" },
          { "title": "Backend TTFB p95", "query": "stats p95(upstream_header_time)", "unit": "seconds" },
          { "title": "Connect p95", "query": "stats p95(upstream_connect_time)", "unit": "seconds" },
          { "title": "Slow > 1s", "query": "stats pct(rt > 1s)" }
        ]},
        { "widgets": [
          { "title": "Slowest endpoints", "query": "stats p95(rt), p95(urt), count by path2 limit 20", "width": 2 },
          { "title": "Backends", "query": "stats count, p95(urt), pct(status >= 500) by upstream_addr" }
        ]},
        { "widgets": [
          { "title": "Slow requests", "query": "rt > 1s | tail 100", "width": 2 },
          { "title": "Getting slower", "query": "rt > 500ms | trend path2" }
        ]}
      ]
    },
    {
      "name": "Checkout",
      "rows": [
        { "widgets": [
          { "title": "Checkout calls", "query": "path = \"/api/checkout*\" | timeseries by status limit 6", "width": 2 },
          { "title": "Checkout latency", "query": "path = \"/api/checkout*\" | timeseries p95(rt) every 1m" }
        ]},
        { "widgets": [
          { "title": "Failed checkouts", "query": "path = \"/api/checkout*\" status >= 500 | tail 50", "width": 2 },
          { "title": "Today", "query": "path = \"/api/checkout*\" | stats count, pct(status >= 500), p95(rt)", "window": "24h" }
        ]}
      ]
    }
  ]
}
```

Inside JSON, double quotes in a query must be escaped as `\"`, and every
backslash must be doubled. In a query string, a backslash only escapes a
quote or another backslash, so `\.` reaches the regexp unchanged. Both of
these give the regexp `\.env`:

```json
{ "title": "env probes", "query": "path ~ '\\.env' | top ip" },
{ "title": "env probes", "query": "path ~ \"\\.env\" | top ip" }
```

### Validating

```sh
$ datacat check -c datacat.json
ok: 2 sources, 3 tabs, 22 widgets

$ datacat check -c broken.json
tab "Latency" widget "p50": at 6: p50 needs a field: p50(field)
```

Broken widgets show their error in the dashboard too, and the rest keep
working.

---

## 4. IP locations

datacat can turn client IPs into a country, city and network owner. It's off
by default, because it sends your visitors' IP addresses to a third-party
lookup service. Turn it on in the config:

```json
{ "geo": { "provider": "ip-api" } }
```

or for one run with `-geo ip-api`. The built-in dashboard then gets a
**Geo** tab, and these fields work in any query:

| field | meaning |
|---|---|
| `country` | country name: `Germany` |
| `cc` | ISO country code: `DE` |
| `region` | region or state (ip-api only) |
| `city` | city (ip-api only) |
| `org` | ISP or organisation that owns the address |
| `asn` | autonomous system: `AS3320` |

```sh
top country
timeseries by country limit 6
country != "United States" | top path
status = 404 | stats count, distinct(ip) by org     # which networks scan you
cc in (CN, RU) | stats count by asn
```

A record whose IP isn't located shows a placeholder, so it stays visible in
tables instead of vanishing:

| value | meaning |
|---|---|
| `(pending)` | queued, the answer hasn't arrived yet |
| `(private)` | private, loopback or reserved address (10.x, 192.168.x, ::1, ...). Never sent anywhere |
| `(unknown)` | not an IP, the service had no answer, or the provider doesn't supply this field |
| `(geo off)` | there's no `geo` section in the config |

### Staying inside the free tier

datacat makes as few requests as it can:

- **Lazy.** An IP is looked up only when a query reads one of the location
  fields. With no geo widgets on screen, no requests are made.
- **Deduplicated.** Each address goes into a pending set once, however many
  requests it made, and is resolved once.
- **Batched.** One request resolves up to 100 IPs on ip-api, or 1000 on
  ipinfo.
- **Paced.** Requests are spaced to the provider's free limit, and datacat
  backs off when the service says the limit is used up (ip-api's `X-Rl` /
  `X-Ttl` headers, or HTTP 429). It never hammers the service into a ban.
- **Cached on disk.** Answers are kept for 30 days in your user cache
  directory (`~/Library/Caches/datacat/` on macOS, `~/.cache/datacat/` on
  Linux), so a restart doesn't spend the quota again.

At ip-api's free rate (15 batches of 100 per minute) that's about 1,500 new
IPs a minute. On a first run over a large log, the Geo tab fills in over a
few minutes. The footer shows how many IPs are located and queued. `datacat
query` waits for the lookups before it prints, with progress on stderr;
Ctrl-C prints what's resolved so far.

### Providers

| provider | key | gives | free limit |
|---|---|---|---|
| `ip-api` | none | country, region, city, org, ASN | 15 requests/min × 100 IPs, non-commercial use only, plain HTTP |
| `ip-api` + key | [pro](https://members.ip-api.com/) key | same, over HTTPS | paid: unlimited, commercial use OK |
| `ipinfo` | free [IPinfo Lite](https://ipinfo.io/lite) token | country, org, ASN (no city) | no request quota, 1000 IPs per request |

All options:

```json
"geo": {
  "provider": "ip-api",
  "key": "$GEO_KEY",
  "rate_limit": 15,
  "cache": "~/.cache/datacat/geo.json",
  "cache_ttl": "30d"
}
```

- **`provider`**: `ip-api`, `ipinfo` or `off`.
- **`key`**: the API key or token. Write `"$NAME"` to read it from an
  environment variable and keep it out of the file. Without a `key`, datacat
  also reads `$DATACAT_GEO_KEY`. On ip-api, a key switches to the paid pro
  endpoint.
- **`rate_limit`**: requests per minute. The default is the provider's free
  limit (15 for ip-api, 60 for ipinfo, 600 for ip-api pro).
- **`cache`**: the cache file. `"off"` keeps answers in memory only.
- **`cache_ttl`**: how long a cached answer is trusted (`30d`, `12h`).
- **`url`**: overrides the endpoint, e.g. for a proxy or a test server.

Each provider keeps its own cache file, since they don't return the same
fields.

Behind a load balancer or CDN, `$remote_addr` is the proxy, not the visitor.
Fix that in nginx with `set_real_ip_from` and `real_ip_header` (the realip
module), so the log records the real client.

---

## 5. Using an LLM

There are two ways to have an LLM look at your logs. Paste it a report, or
let it ask its own questions over MCP.

### The report

The Report tab (`r`) sums everything up as plain text: totals against the
previous half of the range, a timeline, status codes, domains, top, failing,
slow and trending paths, clients, scanners and the latest error lines. It
follows the dashboard's window, zoom and filter, and updates every 10 seconds
unless paused. `c` copies it. Over ssh, the copy goes through your terminal
(OSC 52), which some terminals block.

The same text from the shell:

```sh
datacat report access.log                       # everything in the file
datacat report -window 24h -filter 'host = api.example.com' web1:/var/log/nginx/access.log
```

A report is about 15 KB. Query string values are masked (`?token=***`), since
they often hold secrets. IPs and paths are not.

### The MCP server

```sh
datacat -mcp access.log                 # http://127.0.0.1:7332/mcp
datacat -mcp=9000 access.log            # another port on 127.0.0.1
datacat -mcp=0.0.0.0:7332 access.log    # reachable from other machines, needs a token
```

A value needs the `=`: in `-mcp 9000`, the 9000 would be read as a log file.
The server runs as long as the dashboard is open. The footer shows how many
calls it served.

Connect Claude Code once. It finds the server again on later runs:

```sh
claude mcp add --transport http datacat http://127.0.0.1:7332/mcp
```

For other clients, add a server of type "streamable HTTP" with that URL.

| tool | what it does |
|---|---|
| `summary` | the report above, for any range and filter |
| `query` | runs one query in [datacat's language](#2-the-query-language) |
| `status` | sources, their errors, the time range in memory, and fields your log format lacks |

There is also a prompt, `investigate`, with an optional focus. In Claude Code:
`/mcp__datacat__investigate`.

The tools see every loaded record, whatever the dashboard's filter, window or
zoom is set to. They only see what is in memory, so raise `max_records` or
`-n` to let the LLM look further back.

### Security

- The tools only read. Nothing can change the dashboard or reach your servers.
- By default only programs on your machine can connect, and requests from web
  pages are refused.
- To require a token, set `DATACAT_MCP_TOKEN` before starting datacat. It is
  mandatory when listening on anything but 127.0.0.1. Clients send it as a
  header:

  ```sh
  claude mcp add --transport http datacat http://web1:7332/mcp --header "Authorization: Bearer $DATACAT_MCP_TOKEN"
  ```

  The connection itself is plain HTTP. Across an untrusted network, keep
  datacat on 127.0.0.1 and use an ssh tunnel.
- What the LLM reads goes to its provider: client IPs, paths, user agents and,
  unlike in the report, `tail` lines with full query strings.
- Attackers choose their own paths and user agents, so a log line can contain
  text aimed at an LLM. The tools tell it to treat logs as data, but that is
  no guarantee. Be careful with an LLM that can also run commands unattended.
