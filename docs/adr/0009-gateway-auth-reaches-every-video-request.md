# The gateway auth header goes on every request for a channel's video

`origin.auth_header` and `origin.auth_value` set one header the gateway sends to origins. Sent only with MPD and playlist requests, it would leave an origin that guards its segments with the same token as its manifest serving the manifest and refusing every segment.

Every request for a channel's video (MPD, playlist, segment, init, SegmentBase byte range and AES-128 key) carries the gateway auth header after the channel's own `fetch_headers`, so the gateway value wins over a same-named channel one. All of these requests go through one `fetch.Origin` per channel, shared by the watcher, the segment fetcher and the key cache; a VOD fetching its withheld segments builds its own from the same configuration. The header goes to whatever host a request names, including one a redirect leads to, with one exception that Go's HTTP client makes: on a redirect to a host outside the original domain and its subdomains it drops the sensitive headers (`Authorization`, `Proxy-Authorization`, `WWW-Authenticate`, `Proxy-Authenticate`, `Cookie`, `Cookie2`), so a gateway header with one of those names stops there, while one with any other name follows the redirect. We chose this over sending it only to the host of the channel's source URL: a channel's video is one task, and an operator who sets the header expects the whole task to authenticate with it. License requests are not video requests and keep their own headers (`internal/license`).

## Consequences

- When segments or keys live on another host, a CDN or a key server, that host receives the gateway token too. Neither `auth_header` nor a channel's `fetch_headers` can be limited to some hosts; a token that must not reach a host cannot be configured for a channel whose video that host serves.
- A request the origin did not need authenticated now carries the header anyway; origins ignore headers they do not check.
