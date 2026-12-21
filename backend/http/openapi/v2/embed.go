package openapiv2

import "embed"

//go:embed uns.json
var Specification []byte

//go:embed uns.en.json
var EnglishSpecification []byte

//go:embed swagger-ui/swagger-ui.css swagger-ui/swagger-ui-bundle.js
//go:embed swagger-ui/LICENSE swagger-ui/NOTICE swagger-ui/swagger-ui-bundle.js.LICENSE.txt
var SwaggerUIAssets embed.FS
