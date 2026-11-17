package spec

import _ "embed"

// Schema is the JSON Schema of a dashboard spec.
//
//go:embed schema.json
var Schema string
