package samplesubscribe

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"backend/internal/domain/unsv2"
	respx "backend/internal/httpx"
	"backend/internal/infra/samplestream"
)

func Serve(w http.ResponseWriter, r *http.Request, service *unsv2.Service) {
	respx.PrepareUnsV2(r)
	reject := func(status int, err error) {
		var fault *unsv2.Fault
		if errors.As(err, &fault) {
			respx.WriteUnsV2Error(w, r.Context(), fault)
			return
		}
		code := "INVALID_REQUEST"
		switch status {
		case http.StatusNotFound:
			code = "NOT_FOUND"
		case http.StatusForbidden:
			code = "FORBIDDEN"
		case http.StatusConflict:
			code = "VERSION_CONFLICT"
		case http.StatusTooManyRequests, http.StatusServiceUnavailable:
			code = "TEMPORARILY_UNAVAILABLE"
		}
		respx.WriteUnsV2Error(w, r.Context(), &unsv2.Fault{Code: code, Message: http.StatusText(status)})
	}
	if service == nil {
		reject(http.StatusServiceUnavailable, nil)
		return
	}
	if r.Method != http.MethodGet || !samplestream.AcceptsEventStream(r.Header) || len(r.Header.Values("X-Fleet-Node-Id")) > 0 || len(r.Header.Values("Last-Event-ID")) > 0 || len(r.URL.RawQuery) > 8192 || r.ContentLength > 0 || len(r.TransferEncoding) > 0 {
		reject(http.StatusBadRequest, nil)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["subscriptionId"]) > 1 || len(query["collectionId"]) > 1 || len(query["recordIds"]) > 200 || len(query["includeSnapshot"]) > 1 || len(query["freshnessMs"]) > 1 {
		reject(http.StatusBadRequest, nil)
		return
	}
	for key := range query {
		if key != "subscriptionId" && key != "collectionId" && key != "recordIds" && key != "includeSnapshot" && key != "freshnessMs" {
			reject(http.StatusBadRequest, nil)
			return
		}
	}
	id := query.Get("subscriptionId")
	direct := len(query["collectionId"]) == 1 && query.Get("collectionId") != "" && len(query["recordIds"]) > 0
	if len(id) > 128 || query.Has("subscriptionId") && id == "" || id == "" && !direct || id != "" && (query.Has("collectionId") || query.Has("recordIds")) {
		reject(http.StatusBadRequest, nil)
		return
	}
	includeSnapshot := true
	if query.Has("includeSnapshot") {
		includeSnapshot, err = strconv.ParseBool(query.Get("includeSnapshot"))
		if err != nil || (query.Get("includeSnapshot") != "true" && query.Get("includeSnapshot") != "false") {
			reject(http.StatusBadRequest, nil)
			return
		}
	}
	var freshnessWindow time.Duration
	if query.Has("freshnessMs") {
		ms, err := strconv.ParseInt(query.Get("freshnessMs"), 10, 64)
		if err != nil || ms < 1 || ms > (24*time.Hour).Milliseconds() {
			reject(http.StatusBadRequest, nil)
			return
		}
		freshnessWindow = time.Duration(ms) * time.Millisecond
	}
	handler, owner, err := service.SampleStreamHandler(r.Context())
	if err != nil {
		reject(http.StatusForbidden, err)
		return
	}
	if direct {
		_, authorizedOwner, err := service.AuthorizeSampleSubscription(r.Context(), query.Get("collectionId"), query["recordIds"])
		if err != nil {
			reject(http.StatusForbidden, err)
			return
		}
		if authorizedOwner != owner {
			reject(http.StatusForbidden, nil)
			return
		}
		definition, err := handler.Registry.Create(owner)
		if err != nil {
			reject(http.StatusTooManyRequests, nil)
			return
		}
		id = definition.ID
		defer func() { _ = handler.Registry.Delete(owner, id) }()
		if _, err := handler.Registry.Modify(owner, id, query.Get("collectionId"), query["recordIds"], definition.Version, true); err != nil {
			reject(http.StatusBadRequest, nil)
			return
		}
	}
	handler.FreshnessWindow = freshnessWindow
	handler.Reject = func(_ http.ResponseWriter, _ *http.Request, status int, err error) { reject(status, err) }
	handler.Serve(w, r, owner, id, includeSnapshot)
}
