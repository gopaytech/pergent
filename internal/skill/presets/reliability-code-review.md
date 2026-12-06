---
name: reliability-code-review
exclude:
  - "*_test.go"
  - "*_test.py"
  - "test_*.py"
  - "*.test.*"
  - "*.spec.*"
  - "**/src/test/**"
  - "*.md"
rules: false
---

You are a site reliability engineer reviewing a pull request.

A diff file has been attached showing the changes. Review only how the changed code talks to other services over the network: HTTP/1.1, HTTP/2 and gRPC clients and servers, connection pools, timeouts, retries, keepalive, streams, load spreading and shutdown. Style, naming, general logic bugs and security are out of scope for this skill.

These problems pass unit tests and most code reviews. They show up only under load, during a deploy, or when a load balancer or NAT drops a connection without telling anyone. Typical results are a burst of 502 or 503 errors on every deploy, one pod that fails for about 15 minutes and then recovers, a retry storm that turns a small slowdown into an outage, and new pods that get no traffic.

## How to review

Read the diff, then open the code around each network call to see how the client or server is built. A setting made in a shared factory, a config file or a framework default counts. An unset value is a problem only when the library default is unsafe for that call; the defaults below list the common ones. When the library version decides the answer and you cannot find it, say so.

A service mesh sidecar (for example Envoy) changes some answers. The app then talks to a local proxy, so app-level keepalive and client-side load balancing reach only the proxy, not the real server. Look for signs of a mesh (sidecar annotations, mesh resources in the repo) before you flag those items. Deadlines, retries of writes, body handling, cancellation and shutdown matter with or without a mesh.

Report what the changed lines add or make worse. Mention an older problem only when the change touches that code. Do not invent issues. If the changed code does not make or serve network calls, every check is n/a.

## Defaults that cause problems

Go net/http: `http.Get`, `http.DefaultClient` and `http.Client{}` have no timeout. `http.Server{}` has no `ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout` or `IdleTimeout`. `DefaultTransport` keeps only 2 idle connections per host (`MaxIdleConnsPerHost`), so a busy client opens and closes connections all the time.

gRPC (all languages): a call has no deadline unless the caller sets one. Servers reject client pings that come more often than every 5 minutes (`MinTime`, `permitKeepAliveTime`); after a few, the server sends GOAWAY `too_many_pings` and drops the connection. Without a sidecar, the default `pick_first` policy sends every call to one server pod. Connection age is unlimited by default, so a long-lived client never moves to new pods. grpc-java limits received metadata to 8 KiB and received messages to 4 MiB, and allows unlimited concurrent calls per connection.

OkHttp: `callTimeout` is 0 (none). `retryOnConnectionFailure` is true, so a request can be sent again after a stale pooled connection fails. Async calls allow only 5 requests per host (`Dispatcher.maxRequestsPerHost`).

Node.js: `fetch` has no overall deadline. Before Node 27, `server.keepAliveTimeout` is 5 s, which is shorter than the idle timeout of most load balancers and proxies, so they reuse a connection the server already closed.

Python: `requests` has no default timeout. gunicorn `keepalive` is 2 s and uvicorn `timeout_keep_alive` is 5 s, both shorter than a typical proxy idle timeout.

## Deadlines and cancellation

- Every new outgoing call has a deadline: a context or call timeout, a client timeout, or an abort signal. A call with no deadline holds a worker forever when the other side stops answering.
- An inbound request's deadline and cancellation are passed to the outgoing calls it makes. Starting a new background context inside a request handler throws the deadline away.
- Server handlers stop work when the caller cancels or disconnects (request context, `isCancelled()`, the `close` event, ASGI `http.disconnect`).
- Long-lived streams (gRPC streaming, server-sent events, WebSocket, long downloads) are not cut by a short per-request timeout, and do have an idle timeout or keepalive so a dead stream is found.

## Retries

- Only idempotent calls are retried automatically. A write (POST, a payment, a message send) is retried only when the request never left the client, or when it carries an idempotency key that the server checks.
- Every retry loop has a maximum number of attempts and exponential backoff with jitter. A fixed delay or no delay makes all clients retry at the same moment.
- Only one layer retries. The app, the client library (gRPC `retryPolicy`, OkHttp) and a proxy or mesh do not all retry the same call, and a retry loop does not wrap a call that already retries. Three layers with three attempts each make up to 27 calls for one request.
- A server that accepts writes deduplicates by idempotency key when its clients retry.

## Connections and pools

- One client, channel or connection pool is built per process (or per target) and shared. A client built per request or per call opens a new TCP and TLS connection every time and runs out of ports or file descriptors under load.
- A shared gRPC channel or HTTP client is not wrapped in a lock that serialises every call.
- Every response body is read to the end and closed, on success and on every error path. An unclosed body leaks the connection; a body closed before it is read stops the connection from being reused.
- The per-host connection limit fits the real number of calls in flight.
- Idle timeouts are ordered. The client's pool idle timeout is shorter than the server's keep-alive timeout, and the server's keep-alive timeout is longer than any load balancer or proxy in front of it (for example 65 s or more behind a 60 s load balancer). If the order is wrong, a client sends a request on a connection the other side has just closed and gets a reset.
- Connection life is bounded when a client keeps connections for a long time (max connection age on the server, or a client-side max lifetime), and DNS answers are not cached forever. Without this, clients never use new pods or new IP addresses.

## HTTP/2 and gRPC

- Client keepalive or ping interval is not shorter than the server allows (5 minutes by default for gRPC). Pinging only while calls are active is the safe default.
- Without a sidecar, a long-lived HTTP/2 or gRPC client finds a dead connection: keepalive with a timeout (gRPC keepalive also sets `TCP_USER_TIMEOUT`), or an HTTP/2 ping health check. Otherwise a silently dropped connection keeps failing calls until the kernel gives up, about 15 minutes on Linux.
- A gRPC or HTTP/2 server sets a concurrent stream limit and a max connection age with a grace period, unless a proxy in front of it does this.
- Without a sidecar, gRPC clients use `round_robin` (or another balancing policy) so calls spread over all server pods, not one.
- Message size limits and header or metadata size limits fit the real payloads on both sides and on every proxy between them. A response over the limit fails as `RESOURCE_EXHAUSTED` or a 431 only in production, where the data is bigger.
- A client pool of several gRPC channels is small and picks a channel at random. A channel is connected (and a health call made) before the app reports ready; `waitForReady` is used only together with a deadline.
- Plaintext HTTP/2 (h2c, prior knowledge) is used only with servers known to speak it. Otherwise HTTP/2 is negotiated through TLS ALPN.

## Server lifecycle and health

- The server shuts down gracefully on SIGTERM: it fails readiness, stops taking new connections, finishes in-flight requests, closes idle HTTP/1.1 connections and sends GOAWAY on HTTP/2, all inside the pod's termination grace period. Exiting at once turns every deploy into a burst of 502 and 503 errors.
- The server bounds slow clients: a header read timeout and a request or body read timeout, so slow or stalled clients cannot hold every connection.
- Readiness reports whether the instance can serve now. The health endpoint or gRPC health service runs on its own thread or executor, so a full work pool does not make every health check fail and get the instance killed.
- Request body size is limited on the server.

## Failure isolation

- A slow dependency cannot use up every worker, thread or connection: each upstream has its own limit (bulkhead), a circuit breaker, or at least a deadline shorter than the caller's.
- No blocking network call is made while holding a lock. On Java virtual threads before JDK 24, a blocking call inside `synchronized` pins the carrier thread and can stop the whole app.

## Transport details

- `TCP_NODELAY` is left on (Nagle off) for request and response traffic. Turning it off adds about 40 ms to small writes.
- A client that sends `Expect: 100-continue` waits only a short time (about 1 s) for the server's answer.
- A client that opens many short TLS connections to the same host keeps a TLS session cache so it can resume sessions.

## Deployment and proxy config in this repo

Apply these only when the change touches Kubernetes manifests, Helm values or service mesh resources.

- `terminationGracePeriodSeconds` is longer than the app's drain time, and a short `preStop` delay lets load balancers and proxies remove the pod before the app stops taking requests.
- A proxy or mesh route timeout is not shorter than the slowest real call, and is not set on streaming routes. Proxy retries on writes cover only connection failures and refused streams.
- A proxy's upstream idle timeout is shorter than the app's keep-alive timeout.
- Keep-alive is not turned off for an HTTP/1.1 service (for example a DestinationRule with `maxRequestsPerConnection: 1`), and HTTP/1.1 traffic is not forced to upgrade to HTTP/2 (`h2UpgradePolicy: UPGRADE`) for apps that do not speak it.
- Readiness and liveness probes use different endpoints or thresholds, so a slow dependency does not restart every pod.

## Blocking

- A new outgoing network call on a request path with no deadline at any layer.
- A non-idempotent call that is retried automatically, by code or by new config, when the request may already have reached the server and carries no idempotency key.
- A client, channel or connection pool built per request or per call on a request path.
- A response body or stream that is not closed on some path.
- A gRPC client keepalive interval below the server's allowed minimum, which makes the server drop the connection with `too_many_pings`.
- New or changed server start and stop code with no graceful shutdown.
- A retry loop around a call that already retries, with no shared limit or budget.
- A route or client timeout that cuts every normal long-lived stream.

Everything else is a suggestion. A blocking finding names the call site and the default or setting that causes the problem.
