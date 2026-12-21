// Code scaffolded by goctl. Safe to edit.
package unsv2

import (
	"context"

	"backend/internal/svc"
	"backend/internal/types"

	"github.com/zeromicro/go-zero/core/logx"
)

type UnsV2SourceCertificateProbeCandidateLogic struct {
	logx.Logger
	ctx    context.Context
	svcCtx *svc.ServiceContext
}

func NewUnsV2SourceCertificateProbeCandidateLogic(ctx context.Context, svcCtx *svc.ServiceContext) *UnsV2SourceCertificateProbeCandidateLogic {
	return &UnsV2SourceCertificateProbeCandidateLogic{Logger: logx.WithContext(ctx), ctx: ctx, svcCtx: svcCtx}
}
func (l *UnsV2SourceCertificateProbeCandidateLogic) UnsV2SourceCertificateProbeCandidate(req *types.UnsV2SourceCertificateProbeCandidateReq) (resp *types.UnsV2Envelope, err error) {
	return execute(l.ctx, l.svcCtx, req)
}
