package unstemplate

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"time"

	domainunstemplate "backend/internal/domain/unstemplate"
	respx "backend/internal/httpx"
	logicunstemplate "backend/internal/logic/core/unstemplate"
	"backend/internal/svc"
	"backend/internal/types"

	gozerohttpx "github.com/zeromicro/go-zero/rest/httpx"
)

func UnstemplateSummaryHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := svcCtx.App.Unstemplate.Exportable(r.Context())
		if err != nil {
			respx.WriteError(w, err)
			return
		}
		gozerohttpx.OkJson(w, respx.Envelope(data))
	}
}

func UnstemplateExportHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req types.UnstemplateExportReq
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				respx.WriteError(w, respx.NewHTTPError(http.StatusBadRequest, "invalid export request: "+err.Error()))
				return
			}
		}
		result, err := svcCtx.App.Unstemplate.Export(r.Context(), domainunstemplate.ExportOptions{
			IncludeRecords: req.IncludeRecords,
			All:            req.All,
			NodeIDs:        req.NodeIds,
			CollectionIDs:  req.CollectionIds,
			Name:           req.Name,
		})
		if err != nil {
			respx.WriteError(w, err)
			return
		}
		defer os.Remove(result.Path)
		f, err := os.Open(result.Path)
		if err != nil {
			respx.WriteError(w, err)
			return
		}
		defer f.Close()
		if summary, err := json.Marshal(result.Summary); err == nil {
			w.Header().Set("X-Unstemplate-Summary", string(summary))
		}
		w.Header().Set("Content-Type", "application/zip")
		disposition := mime.FormatMediaType("attachment", map[string]string{"filename": result.Name})
		if disposition == "" {
			disposition = `attachment; filename="uns-template.zip"`
		}
		w.Header().Set("Content-Disposition", disposition)
		http.ServeContent(w, r, result.Name, time.Now(), f)
	}
}

func UnstemplatePreviewHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req types.UnstemplatePreviewReq
		if err := gozerohttpx.Parse(r, &req); err != nil {
			respx.WriteError(w, respx.NewHTTPError(http.StatusBadRequest, "invalid preview request: "+err.Error()))
			return
		}
		l := logicunstemplate.NewUnstemplatePreviewLogic(r.Context(), svcCtx)
		resp, err := l.UnstemplatePreview(&req)
		if err != nil {
			if errors.Is(err, domainunstemplate.ErrConflict) {
				respx.WriteError(w, respx.NewHTTPError(http.StatusConflict, err.Error()))
				return
			}
			respx.WriteError(w, err)
			return
		}
		gozerohttpx.OkJson(w, resp)
	}
}

func UnstemplateImportHandler(svcCtx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req types.UnstemplateImportReq
		if err := gozerohttpx.Parse(r, &req); err != nil {
			respx.WriteError(w, respx.NewHTTPError(http.StatusBadRequest, "invalid import request: "+err.Error()))
			return
		}
		l := logicunstemplate.NewUnstemplateImportLogic(r.Context(), svcCtx)
		resp, err := l.UnstemplateImport(&req)
		if err != nil {
			if errors.Is(err, domainunstemplate.ErrConflict) {
				respx.WriteError(w, respx.NewHTTPError(http.StatusConflict, err.Error()))
				return
			}
			respx.WriteError(w, err)
			return
		}
		gozerohttpx.OkJson(w, resp)
	}
}
