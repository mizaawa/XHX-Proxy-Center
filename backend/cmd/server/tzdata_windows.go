package main

// Standalone Windows archives have neither a Unix zoneinfo database nor the
// build runner's GOROOT. Keep configured IANA zones usable without a Go SDK.
import _ "time/tzdata"
