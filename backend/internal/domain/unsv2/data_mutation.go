package unsv2

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"backend/internal/contextx"
	"backend/internal/repo"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Range mutations keep their result and intent receipt in the same transaction.
func (s *Service) dataMutation(ctx context.Context, operation, collection, permission, key string, canonical []byte, dryRun bool, run func(context.Context, *gorm.DB) (map[string]any, error)) (map[string]any, error) {
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	release, err := s.admitDataWork(bounded)
	if err != nil {
		return nil, err
	}
	defer release()
	identity := ""
	if key != "" {
		identity, err = requestIdentity(ctx, key)
		if err != nil {
			return nil, err
		}
	}
	sum := sha256.Sum256(append([]byte(operation+"\n"), canonical...))
	digest := hex.EncodeToString(sum[:])
	var result map[string]any
	completed := false
	err = repo.MetadataEventTransaction(bounded, repo.GetUnsConn(bounded), func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL statement_timeout='30000ms'").Error; err != nil {
			return err
		}
		bound := repo.WithUnsTransaction(tx.Statement.Context, tx)
		checked := bound
		if subject, ok := contextx.SubjectFrom(bound); ok && s.refresh != nil {
			fresh, err := s.refresh(bound, subject)
			if err != nil {
				return err
			}
			checked = contextx.WithSubject(bound, fresh)
		}
		var err error
		bound = checked
		if permission == "delete" {
			if err := require(bound, "uns.delete"); err != nil {
				return err
			}
			if appIdentity(bound) != "" {
				return problem("FORBIDDEN", "App credentials cannot delete exact Samples")
			}
		} else if err := authorizeCollection(bound, permission, collection); err != nil {
			return err
		}
		if permission == "write" {
			if err := authorizeCollection(bound, "read", collection); err != nil {
				return err
			}
		}
		if err := repo.RequireLocalCollection(bound, collection); err != nil {
			return classify(err)
		}
		if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(814206108)").Error; err != nil {
			return err
		}
		if identity != "" {
			if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,812300001))", identity).Error; err != nil {
				return err
			}
			var rows []repo.UnsMeta
			if err := tx.Where("kind='task' AND id IN ?", []string{"api-receipt-" + identity, "api-job-" + identity}).Find(&rows).Error; err != nil {
				return err
			}
			if len(rows) > 0 {
				var saved struct {
					Type     string
					Digest   string
					Response map[string]any
				}
				if len(rows) != 1 || json.Unmarshal(rows[0].Data, &saved) != nil || saved.Type != "apiDataMutation" || saved.Digest != digest {
					return problem("IDEMPOTENCY_CONFLICT", "same key belongs to another request")
				}
				result = saved.Response
				if operation == "recordUpdateManyAtomic" {
					result["replayed"] = true
				}
				completed = true
				return nil
			}
		}
		result, err = run(bound, tx)
		if err != nil {
			return err
		}
		if dryRun {
			return dryRunRollback
		}
		if identity != "" {
			action := "record.update"
			if permission == "delete" {
				action = "record.delete"
			}
			permissions := []Change{{Action: action, CollectionID: Identity{ID: collection}}}
			data, err := json.Marshal(map[string]any{"type": "apiDataMutation", "digest": digest, "response": result, "outcome": Outcome{Status: "committed"}, "permissions": permissions})
			if err != nil {
				return err
			}
			now := time.Now().UnixMilli()
			if err := tx.Create(&repo.UnsMeta{Kind: "task", ID: "api-receipt-" + identity, Data: data, Revision: 1, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
				return err
			}
		}
		completed = true
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if errors.Is(err, dryRunRollback) {
		return result, nil
	}
	if err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && (pg.Code == "40001" || pg.Code == "40P01") {
			completed = false
		}
		fault, ok := classify(err).(*Fault)
		if ok {
			copy := *fault
			copy.RolledBack = !completed
			copy.Execution = "rolledBack"
			if completed {
				copy.Execution = "unknown"
			}
			return nil, &copy
		}
		return nil, err
	}
	return result, nil
}
