package api

import _ "embed"

// OpenAPI describes every operation of the API, as an OpenAPI 3.1 file. A test
// of the server writes it.
//
//go:embed openapi.json
var OpenAPI []byte
