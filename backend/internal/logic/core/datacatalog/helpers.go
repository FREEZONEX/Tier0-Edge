package datacatalog

import (
	"errors"

	"backend/internal/domain/lineage"
	respx "backend/internal/httpx"
	"backend/internal/logic/logicx"
)

// lineageError maps domain failures to statuses with i18n message keys.
func lineageError(err error) error {
	var field *lineage.FieldError
	switch {
	case errors.As(err, &field) && field.Field == "endpoint" && field.Reason == "notAllowed":
		return respx.NewHTTPError(400, "OpenLineage.error.endpointNotAllowed")
	case errors.As(err, &field) && field.Field == "endpoint":
		return respx.NewHTTPError(400, "OpenLineage.error.endpoint")
	case errors.As(err, &field) && field.Field == "token" && field.Reason == "required":
		return respx.NewHTTPError(400, "OpenLineage.error.tokenRequired")
	case errors.As(err, &field) && field.Field == "token":
		return respx.NewHTTPError(400, "OpenLineage.error.token")
	case errors.As(err, &field) && field.Field == "enabled":
		return respx.NewHTTPError(400, "OpenLineage.error.disabled")
	case errors.Is(err, lineage.ErrInvalidSettings):
		return respx.NewHTTPError(400, "OpenLineage.error.invalid")
	case errors.Is(err, lineage.ErrRevision):
		return respx.NewHTTPError(409, "OpenLineage.error.revision")
	default:
		return logicx.Error(err)
	}
}
