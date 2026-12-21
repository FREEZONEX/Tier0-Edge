package system

// 公开文档只保留公开路由及其可达类型，包含循环引用和 Swagger 2 / OpenAPI 3。
import (
	"crypto/sha512"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrunePublicSchemas(t *testing.T) {
	for _, prefix := range []string{"#/definitions/", "#/components/schemas/"} {
		schemas := map[string]any{"Public": map[string]any{"properties": map[string]any{"child": map[string]any{"$ref": prefix + "Nested"}}}, "Nested": map[string]any{"$ref": prefix + "Public"}, "InternalSecret": map[string]any{"type": "object"}, "OpenapiUnused": map[string]any{"type": "object"}}
		paths := map[string]any{"/uns/sources/create": map[string]any{"post": map[string]any{"schema": map[string]any{"$ref": prefix + "Public"}}}}
		spec := map[string]any{}
		if prefix == "#/definitions/" {
			spec["definitions"] = schemas
		} else {
			spec["components"] = map[string]any{"schemas": schemas}
		}
		pruneOpenAPIV1Schemas(spec, paths)
		var got map[string]any
		if prefix == "#/definitions/" {
			got = spec["definitions"].(map[string]any)
		} else {
			got = spec["components"].(map[string]any)["schemas"].(map[string]any)
		}
		require.Len(t, got, 2)
		require.Contains(t, got, "Public")
		require.Contains(t, got, "Nested")
		require.NotContains(t, got, "InternalSecret")
		require.NotContains(t, got, "OpenapiUnused")
	}
}
func TestPublicPathsExcludeInternal(t *testing.T) {
	paths := normalizeOpenAPIV1Paths(map[string]any{"/api/core/uns/sources": map[string]any{}, "/gateway/private": map[string]any{}, "/openapi/v1/uns/sources/create": map[string]any{"post": map[string]any{}}})
	require.Len(t, paths, 1)
	require.Contains(t, paths, "/uns/sources/create")
}

func TestConnectorPublicSwagger(t *testing.T) {
	t.Chdir("../../../..")
	raw, err := openapiV1NormalizedSwaggerJSON()
	require.NoError(t, err)
	text := string(raw)
	require.Contains(t, text, "/connectors/options")
	require.Contains(t, text, "/connectors/send")
	require.Contains(t, text, "ConnectorSendReq")
	require.NotContains(t, text, "ConnectorConfig")
	require.NotContains(t, text, "ConnectorSaveReq")
	require.NotContains(t, text, "/connectors/save")
}

func TestLegacySwaggerUIRedirectsToV2(t *testing.T) {
	rec := httptest.NewRecorder()
	OpenapiV1SwaggerUIHandler()(rec, httptest.NewRequest(http.MethodGet, "/openapi/v1/swagger", nil))
	require.Equal(t, http.StatusFound, rec.Code)
	require.Equal(t, "/openapi/v2/swagger", rec.Header().Get("Location"))
}

func TestSwaggerUIUsesEmbeddedAssets(t *testing.T) {
	rec := httptest.NewRecorder()
	OpenapiV2SwaggerUIHandler()(rec, httptest.NewRequest(http.MethodGet, "/openapi/v2/swagger", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	require.Contains(t, body, `url: '/openapi/v2/swagger.json?lang=' + language`)
	require.Contains(t, body, `id="documentation-language"`)
	require.Contains(t, body, `validatorUrl: null`)

	assets := OpenapiV2SwaggerAssetHandler()
	for _, name := range []string{"swagger-ui.css", "swagger-ui-bundle.js"} {
		path := "/openapi/v2/swagger-ui/" + name
		asset := httptest.NewRecorder()
		assets(asset, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, asset.Code)
		sum := sha512.Sum384(asset.Body.Bytes())
		require.Contains(t, body, path+`" integrity="sha384-`+base64.StdEncoding.EncodeToString(sum[:])+`"`)
	}
}
