<h1 align="center">datacat</h1>

<p align="center">
  <b>Live dashboards for your nginx access logs, right in the terminal.</b><br>
  Point it at a log file, or at a server over ssh. No agent, no database, no setup.
</p>

<p align="center">
  <img src="docs/img/overview.png" alt="datacat's Overview tab: request count, req/s, 5xx rate, unique IPs and traffic tiles above a requests-by-status chart, top domains, top paths, rising domains and top IPs">
</p>

```sh
go install ella.to/datacat@latest

datacat demo                                    # look around with synthetic traffic
datacat deploy@web1:/var/log/nginx/access.log   # a real server, over ssh
```

## Why datacat

- **Answers in seconds, not a logging stack.** A log platform needs agents,
  storage and a web UI before it shows you a single chart. datacat needs a log
  path. It's one static binary on your laptop, and nothing gets installed on
  the server.
- **Uses the ssh you already have.** `user@host:/path` streams the log with
  `tail -F` using your keys, `~/.ssh/config` and jump hosts. Pass several
  servers and they merge into one dashboard.
- **Live, with history.** It loads old `.gz` rotations, then follows the log
  through rotation. Last week and the last five seconds show up on the same
  charts.
- **One small query language for everything.** `status >= 500 | top path`,
  `timeseries p95(rt) by host`, `trend path2` (what's suddenly rising). Click
  a row to drill in, or drag across a chart to zoom.
- **Reads your format as is.** Paste the `log_format` line from `nginx.conf`.
  The common formats are detected automatically.
- **Shows where traffic comes from.** Optional country, city and network
  lookups through free services. Each IP is looked up once, in batches, and
  cached, so you stay inside the free tier.
- **Works with your LLM.** Start it with `-mcp` and Claude, or any other MCP
  client, can query the live data and look for problems. Or copy the Report
  tab into a chat.
- **Scriptable.** The same queries run from the shell for cron reports and
  quick checks: `datacat query 'status = 404 | top ip' access.log`.
- **Fast.** Half a million requests in memory, a full dashboard pass in about
  200 ms, and the UI never waits on it.

## A quick tour

<table>
  <tr>
    <td width="50%"><img src="docs/img/errors.png" alt="Errors tab"><br><b>Errors:</b> 4xx and 5xx over time, failing paths, and the scanners probing for <code>wp-login.php</code> and <code>.env</code>.</td>
    <td width="50%"><img src="docs/img/performance.png" alt="Performance tab"><br><b>Performance:</b> latency percentiles, the slowest endpoints, and slow requests as they happen.</td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/img/geo.png" alt="Geo tab"><br><b>Geo:</b> requests by country, city and network.</td>
    <td width="50%"><img src="docs/img/explore.png" alt="Explore tab"><br><b>Explore:</b> type any query and get a table or a chart.</td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/img/report.png" alt="Report tab"><br><b>Report:</b> everything summarized as text, one key to copy it into an LLM.</td>
    <td width="50%"></td>
  </tr>
</table>

## Getting started

```sh
datacat /var/log/nginx/access.log                 # local file, followed live
datacat web1:/var/log/nginx/access.log web2:/var/log/nginx/access.log
datacat cmd:'docker logs -f --tail 1000 nginx'    # any command's output
datacat -c datacat.json                           # your own dashboard
```

**Get the most out of it:** the stock `combined` format has no domain or
timing, so the per-domain and latency widgets would stay empty. Add this to
nginx and datacat picks it up automatically:

```nginx
log_format datacat '$remote_addr - $remote_user [$time_local] "$request" '
                '$status $body_bytes_sent "$http_referer" "$http_user_agent" '
                '"$host" $request_time $upstream_response_time';
access_log /var/log/nginx/access.log datacat;
```

| key | action |
|---|---|
| `1`–`9`, `←` `→` | switch tabs (`0` = Explore) |
| `/` | filter every widget, e.g. `host = api.example.com bot = no` |
| click a row | drill down into that value |
| drag on a chart | zoom into that time range (`z` to reset) |
| `w` / `W` | time window: 5m … 7d, all |
| `e` | Explore: run any query |
| `r` | Report: a text summary of everything (`c` copies it) |
| `p`, `q` | pause, quit |

## Queries

```
[filter] [| filter ...] [| stage]
```

```sh
status >= 500 | top path                          # what's failing
timeseries p95(rt) by host every 1m               # latency per domain
stats count, pct(status >= 500), p95(rt) by source   # compare servers
trend path2                                       # what's suddenly popular
status = 404 | stats count, distinct(path) by ip  # who's scanning you
country != "United States" | top city             # with geo lookups on
```

How a widget looks follows from its query: `count` becomes a big number,
`top` and `stats … by` become tables, `timeseries` becomes a chart, and
`tail` shows log lines.

## Let an LLM investigate

```sh
datacat -mcp deploy@web1:/var/log/nginx/access.log
```

In another terminal, tell Claude Code about it once, then ask:

```sh
claude mcp add --transport http datacat http://127.0.0.1:7332/mcp
claude "connect to datacat, investigate my server and tell me about any problems"
```

Any MCP client that speaks streamable HTTP works with the same URL. It can
only read, and only this machine can reach it by default. Without MCP, pipe
the summary instead:

```sh
datacat report -window 24h access.log | claude -p "what is wrong with my server?"
```

Log data, client IPs included, goes to the LLM you connect.
[More in the guide](GUIDE.md#5-using-an-llm).

## Your own dashboards

`datacat init > datacat.json` writes a starting config. datacat loads
`./datacat.json` on its own, and `datacat check` validates it.

```json
{
  "title": "prod",
  "sources": [{ "name": "web1", "type": "ssh", "host": "deploy@web1", "path": "/var/log/nginx/access.log" }],
  "geo": { "provider": "ip-api" },
  "tabs": [{ "name": "API", "rows": [{ "widgets": [
    { "title": "API latency", "query": "host = api.example.com | timeseries p95(rt)", "width": 2 },
    { "title": "Slowest endpoints", "query": "host = api.example.com | stats p95(rt), count by path2" }
  ]}]}]
}
```

Leave out `tabs` to get the built-in Overview, Traffic, Errors, Clients,
Performance and Geo tabs.

## Learn more

[GUIDE.md](GUIDE.md) covers everything in depth:

- sources, ssh and sudo
- custom log formats and other web servers
- the full query language and every field
- every config option
- IP location providers and their free limits
- the report, the MCP tools and securing them

## How it works

Each source streams on its own goroutine into a bounded in-memory ring
(`max_records`, 500k by default). Each record costs about one allocation,
because its fields are substrings of the original line. A background worker
recomputes only the visible tab, and only when something changed. The UI just
draws the latest results, so it stays responsive while big queries run.

Screenshots are rendered from the demo data by `scripts/screenshots.sh`.
