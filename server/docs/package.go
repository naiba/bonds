// Package docs holds the Swagger spec that `swag init` generates into this
// directory (docs.go, swagger.json, swagger.yaml; all gitignored).
//
// This file is committed so the import path exists without generated code:
// Dependabot runs `go mod tidy` on a clean checkout and cannot run swag, so
// without it every Go dependency update failed with "Go cannot find a module
// that provides github.com/naiba/bonds/docs". Building still requires
// `swag init` first: internal/handlers references docs.SwaggerInfo, which only
// the generated file defines.
package docs
