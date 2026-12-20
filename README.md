# Notifykit

A small Go library for templated webhook and email notifications.
Your application owns its events and configuration; Notifykit handles delivery.

## Features

- Synchronous delivery or a bounded queue with multiple workers.
- Direct webhook delivery of application-rendered bytes without routing or retries.
- Typed notification presets with strict YAML, embedded templates and ordered directory overrides.
- Receiver routing and per-receiver template data.
- Opt-in retries with backoff, jitter, and `Retry-After` support.
- HTTP webhooks and SMTP with explicit TLS modes and optional proxy-environment support.
- Optional HTTP response rules: accepted status codes, text/JSON matching, and extracted errors.
- Text and HTML email bodies/templates, structured errors, and graceful shutdown.

## Quick start

Requires Go 1.27 or newer:

```sh
go get github.com/containeroo/notifykit
```

Replace the example URL with your webhook endpoint:

```go
package main

import (
    "context"
    "log"
    "github.com/containeroo/notifykit/notify"
    "github.com/containeroo/notifykit/targets/webhook"
    "github.com/containeroo/notifykit/templates"
)

type Alert struct {
    IDValue string
    Message string
}

func (a Alert) ID() string { return a.IDValue }
func (a Alert) Data(_ string, _ map[string]any, title string) any {
    return map[string]any{"Message": a.Message, "Title": title}
}

func main() {
    title, err := templates.ParseStringTemplate("title", "Service alert")
    if err != nil {
        log.Fatal(err)
    }
    body, err := templates.ParseTemplate(
        "body", `{"text": {{ printf "%s: %s" .Title .Message | json }}}`,
        templates.WithDefaultFuncs(),
    )
    if err != nil {
        log.Fatal(err)
    }
    target := webhook.New(
        webhook.WithURL("https://example.com/webhook"),
        webhook.WithTitleTemplate(title),
        webhook.WithTemplate(body),
        webhook.WithValidateJSON(),
    )
    if err := notify.SendTo(context.Background(), Alert{IDValue: "alert-api-down", Message: "API is down"},
        notify.NewReceiver("ops", target)); err != nil {
        log.Fatal(err)
    }
}
```

Notification IDs are application-owned non-empty strings. Notifykit keeps them stable in logs and retries but does not prescribe a UUID or other format. Queue IDs created by `Manager.Enqueue` remain Notifykit-owned UUIDv7 values.

## Direct webhook delivery

Applications with their own delivery queues or retry scheduling can reuse the
webhook transport directly:

```go
target := webhook.New(
    webhook.WithURL("https://example.com/webhook"),
    webhook.WithValidateJSON(),
    webhook.WithRequestBodyLimit(64 << 10),
    webhook.WithDiscardResponseBody(),
)
result, err := target.SendBody(ctx, []byte(`{"text":"API is down"}`))
```

This sends the body unchanged with no Notifykit-managed retries. `ValidateBody`
checks the body and request settings without sending. See the
[webhooks guide](docs/content/webhooks.md) for response rules and client options.

## Documentation

Start with the [documentation overview](docs/content/index.md) or [getting started](docs/content/getting-started.md). Full guides cover routing, retries, queueing, templates, SMTP, and logging/redaction.

Runnable examples: [single receiver](examples/single/main.go) and [multiple receivers](examples/multiple/main.go).

Documentation is built with [Kumbuka](https://github.com/kumbuka-me/cli); see the [development guide](docs/content/development.md) for build instructions.

## License

[Apache License 2.0](LICENCE).

## Preset catalogs

Use `presets.Sources(bundled, directories...)` with an embedded filesystem and trusted override directories. Each `<kind>/<id>/` contains a strict `preset.yaml`, a required `body.tmpl` and an optional `title.tmpl`. Template files must contain non-whitespace text.

Call `presets.Load[Settings](sources, "webhook", validate)` with your YAML settings type. The optional validator receives each `presets.Bundle[Settings]` before merging, including entries replaced by later directories. Later sources replace whole presets by ID. Results are sorted by ID. Applications own template compilation, connection defaults and payload validation.
