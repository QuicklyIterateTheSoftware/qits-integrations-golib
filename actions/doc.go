// Package actions reads x-qits-action, the extension of a service's OpenAPI
// document that makes an operation a command of the qits CLI. The CLI builds
// its commands from what ReadActions returns. contracts.CheckOpenAPI checks
// the same extension in each service's build. The README describes the format.
package actions
