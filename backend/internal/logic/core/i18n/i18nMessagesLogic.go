// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2-1

package i18n

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"

	respx "backend/internal/httpx"
	langpack "backend/internal/i18n"
	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type I18nMessagesLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

// 获取系统语言包
func NewI18nMessagesLogic(ctx context.Context, svcCtx *svc.ServiceContext) *I18nMessagesLogic {
	return &I18nMessagesLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *I18nMessagesLogic) I18nMessages(req *types.I18nMessagesReq) (resp *types.Envelope, err error) {
	lang := langpack.NormalizeLanguage(req.Lang)
	if strings.TrimSpace(req.Lang) == "" {
		lang = "en-US"
	} else if lang == "" {
		return nil, respx.NewHTTPError(http.StatusBadRequest, "unsupported language")
	}

	data, err := langpack.ReadPack(lang)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, respx.NewHTTPError(http.StatusNotFound, "language pack not found")
		}
		return nil, err
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})

	var messages map[string]string
	if err := json.Unmarshal(data, &messages); err != nil {
		return nil, respx.NewHTTPError(http.StatusInternalServerError, "language pack parse failed")
	}

	return respx.Envelope(map[string]any{"messages": messages}), nil
}
