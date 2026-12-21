package system

import (
	openapiv2 "backend/http/openapi/v2"
	"net/http"
	"strings"
)

func OpenapiV2SwaggerAssetHandler() http.HandlerFunc {
	return http.StripPrefix("/openapi/v2/", http.FileServerFS(openapiv2.SwaggerUIAssets)).ServeHTTP
}

func OpenapiV2SwaggerJSONHandler() http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json; charset=utf-8")
		specification := openapiv2.EnglishSpecification
		language := "en"
		if value := strings.ToLower(strings.TrimSpace(request.URL.Query().Get("lang"))); value == "zh" || value == "zh-cn" {
			specification = openapiv2.Specification
			language = "zh-CN"
		}
		writer.Header().Set("Content-Language", language)
		_, _ = writer.Write(specification)
	}
}
