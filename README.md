# laravel-go-plunk

[![Go Reference](https://pkg.go.dev/badge/github.com/kitze/laravel-go-plunk.svg)](https://pkg.go.dev/github.com/kitze/laravel-go-plunk)
[![Go](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

Plunk Next HTTP mail transport, transactional email client (/v1/send), event tracking (/v1/track), and contacts API for Laravel for Go.

Built for [Laravel for Go (`go.laravel.com`)](https://go.laravel.com).

## Installation

```bash
go get github.com/kitze/laravel-go-plunk
```

## Key Features

- Full Plunk Next HTTP API client supporting `/v1/send`, `/v1/track`, and `/v1/contacts`.
- Drop-in `go.laravel.com/mail` `Transport` and `laravel-go-mail-kit` `Mailer` adapter.
- Supports self-hosted Plunk base URLs, structured field validation errors, and attachments.
- Zero-boilerplate Laravel package wiring with `plunk.New()` and `plunk.From(r)`.

## Quick Start

Register the package in your Laravel for Go `bootstrap/app.go`:

```go
package bootstrap

import (
	"github.com/kitze/laravel-go-plunk"
	laravel "go.laravel.com"
)

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{
			plunk.New(),
		},
	}
}

// Retrieve inside any handler:
// client := plunk.From(r)
```

## Verification

```bash
go vet ./...
go test -race -count=1 ./...
```

## License

MIT — see [LICENSE](LICENSE).
