package sourcestream_test

// 真实内部 Key、鉴权服务、独立 PG 与实际执行器验证零人员恢复；重启后不再提供执行器。
import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/auth"
	domain "backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestRequestRecoveryUsesCurrentOwnerlessServiceKey(t *testing.T) {
	for _, mode := range []string{"current", "write-removed", "revoked", "owner-changed"} {
		t.Run(mode, func(t *testing.T) {
			s, store, sink, manager := actualUnstartedProgramService(t)
			key, secret, err := repo.NewAPIKeyRepo(manager).CreateAPIKey(manager, "request-recovery", 0, 1, "full_access", "internal", "service", []string{"uns.read", "uns.write", "uns.stream.execute"})
			require.NoError(t, err)
			authority := auth.New(manager, "request-recovery-test")
			actor, err := authority.AuthenticateAPIKey(manager, secret)
			require.NoError(t, err)
			require.Zero(t, actor.UserID)
			require.Contains(t, actor.ResourceKeys, "uns.write")
			ctx := contextx.WithSubject(manager, actor)
			publisher, publisherSecret, err := repo.NewAPIKeyRepo(manager).CreateAPIKey(manager, "separate-publisher", 0, 1, "full_access", "internal", "service", []string{"uns.read", "uns.write", "uns.stream.manage"})
			require.NoError(t, err)
			publisherActor, err := authority.AuthenticateAPIKey(manager, publisherSecret)
			require.NoError(t, err)
			publishCtx := contextx.WithSubject(manager, publisherActor)
			// 与生产 bootstrap 相同：确认撤销转领域拒绝，依赖故障才进入重试。
			resolve := func(ctx context.Context, ref repo.ProgramAuthorityRef) (contextx.Subject, error) {
				current, err := authority.ResolveProgramAuthority(ctx, ref)
				if auth.IsUnauthorized(err) {
					return contextx.Subject{}, domain.ErrForbidden
				}
				return current, err
			}
			s.SetProgramAuthorityResolver(resolve)
			var reads atomic.Int32
			s.SetProgramUNS(func(context.Context, int64) (json.RawMessage, error) {
				reads.Add(1)
				return json.RawMessage(`{"value":7}`), nil
			}, sink)
			require.NoError(t, s.StartProgramExecutions(ctx))
			input := actualProgramTopic(t, manager, store, "Recovery witness")
			schema := &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}}, Required: []string{"value"}}
			created, err := unsmeta.New().CreateCollection(manager, "", unsmeta.Document{Name: "Key recovery", RecordSchema: schema})
			require.NoError(t, err)
			collection := created["collection"].(repo.UnsMeta).ID
			code := fmt.Sprintf(`module.exports=api=>{const input=api.uns.use({topicId:"%d",access:"read"});const target=api.uns.use({collectionId:%q,access:"write"});api.stream.onRequest({id:"run"},async()=>{await input.read();await target.write({recordId:"r",record:{value:7}});return {marker:Math.random()};});};`, input, collection)
			view, err := s.SaveStream(publishCtx, 0, 0, actualProgramDocument(code))
			require.NoError(t, err)
			view, err = s.Deploy(publishCtx, view["id"].(int64), view["revision"].(int64), 0, 0)
			require.NoError(t, err)
			streamID, versionID := view["id"].(int64), view["activeVersion"].(int64)
			version, err := repo.NewSourceStreamRepo(store).Version(manager, streamID, versionID)
			require.NoError(t, err)
			plan, err := version.ProgramExecutionPlan()
			require.NoError(t, err)
			require.Equal(t, repo.ProgramAuthorityRef{Kind: "api_key", ID: publisher.ID}, plan.Authority)
			// The execution and its later frozen-output recovery use the actual
			// caller, even after a separate publisher's Key has been revoked.
			require.NoError(t, store.CommonDB().Model(&repo.APIKey{}).Where("id=?", publisher.ID).Update("status", 2).Error)
			require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION public.reject_key_recovery() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'record unavailable'; END $$;
				CREATE TRIGGER reject_key_recovery BEFORE INSERT OR UPDATE ON public.uns_record FOR EACH ROW EXECUTE FUNCTION public.reject_key_recovery()`).Error)
			_, err = s.InvokeEntry(ctx, streamID, versionID, "run", "ownerless-recovery", nil, 3000)
			require.Error(t, err)
			r := repo.NewSourceStreamRepo(store)
			runs, total, err := r.Runs(ctx, repo.StreamRunFilter{StreamID: streamID})
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			task, err := r.Task(ctx, runs[0].ID)
			require.NoError(t, err)
			var summary struct {
				Identity struct {
					UserID  int64  `json:"userId"`
					KeyID   int64  `json:"keyId"`
					KeyType string `json:"keyType"`
				} `json:"requestIdentity"`
			}
			require.NoError(t, json.Unmarshal([]byte(runs[0].Summary), &summary))
			require.Zero(t, summary.Identity.UserID)
			require.Equal(t, key.ID, summary.Identity.KeyID)
			require.Equal(t, "service", summary.Identity.KeyType)
			s.Close()
			switch mode {
			case "write-removed":
				require.NoError(t, store.CommonDB().Model(&repo.APIKey{}).Where("id=?", key.ID).Update("resource_keys", "uns.read,uns.stream.execute").Error)
			case "revoked":
				require.NoError(t, store.CommonDB().Model(&repo.APIKey{}).Where("id=?", key.ID).Update("status", 2).Error)
			case "owner-changed":
				require.NoError(t, store.CommonDB().Model(&repo.APIKey{}).Where("id=?", key.ID).Update("owner_id", 1).Error)
			}
			require.NoError(t, store.UnsDB().Exec(`DROP TRIGGER reject_key_recovery ON public.uns_record; DROP FUNCTION public.reject_key_recovery()`).Error)
			resumer := domain.New(nil, nil, "")
			resumer.SetProgramUNS(nil, sink)
			resumer.SetProgramAuthorityResolver(resolve)
			require.NoError(t, resumer.StartProgramExecutions(context.Background()))
			t.Cleanup(resumer.Close)
			want := "completed"
			if mode != "current" {
				want = "quarantined"
			}
			require.Eventually(t, func() bool {
				var state string
				return store.UnsDB().Table("public.uns_stream_run_owner").Where("run_id=?", task.ID).Pluck("recovery_state", &state).Error == nil && state == want
			}, 20*time.Second, 100*time.Millisecond)
			require.EqualValues(t, 1, reads.Load(), "恢复不得再次执行脚本或 Source 调用")
			var records int64
			require.NoError(t, store.UnsDB().Model(&repo.UnsRecord{}).Where("collection_id=?", collection).Count(&records).Error)
			if mode == "current" {
				require.EqualValues(t, 1, records)
				stored, err := r.Task(ctx, task.ID)
				require.NoError(t, err)
				require.Equal(t, task.Output, stored.Output)
			} else {
				require.Zero(t, records)
			}
		})
	}
}
