package unsv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// appCollectionsList is governance metadata, never an App workload operation.
// Ownership comes only from server-managed native_owner_app, not from grants.
func (s *Service) appCollectionsList(ctx context.Context, raw json.RawMessage) (any, error) {
	var request struct {
		AppID string `json:"appId"`
	}
	if err := Decode(raw, &request); err != nil {
		return nil, err
	}
	if err := require(ctx, "uns.read"); err != nil {
		return nil, err
	}
	actor, _ := contextx.SubjectFrom(ctx)
	if actor.MCPRestricted || actor.APIKeyAppID != "" || actor.APIKeyUsageType == repo.APIKeyUsageAppData || actor.KeyType == "app" {
		return nil, problem("FORBIDDEN", "App keys use App context or ensure results")
	}
	id, err := uuid.Parse(request.AppID)
	if err != nil || id.String() != request.AppID {
		return nil, invalid("appId", "canonical App UUID required")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var collections []map[string]any
	err = repo.GetUnsConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(814206108)").Error; err != nil {
			return err
		}
		ctx := repo.WithUnsTransaction(ctx, tx)
		aliases, err := installedAppCollectionAliases(ctx, request.AppID)
		if err != nil {
			return err
		}
		var rows []repo.UnsMeta
		if err := tx.Where("kind='collection' AND native_owner_app=? AND mount_id IS NULL", request.AppID).Order("id").Find(&rows).Error; err != nil {
			return err
		}
		collections = []map[string]any{}
		for _, row := range rows {
			alias := aliases[row.ID]
			if alias == "" {
				// A display name is not an alias. Fail rather than inventing an
				// identity for an owned Collection whose import evidence is gone.
				return problem("UNSUPPORTED_CAPABILITY", "An owned Collection has no retained App alias; review its installation metadata")
			}
			var doc unsmeta.Document
			if err := decodeNumberJSON(row.Data, &doc); err != nil {
				return err
			}
			states := []unsmeta.IndexState{}
			if row.DeletedAt == 0 {
				queryStates, err := unsmeta.QueryIndexStates(ctx, row.ID, doc)
				if err != nil {
					return err
				}
				states = unsmeta.IndexStates(queryStates, doc)
			}
			indexes := doc.Indexes
			if indexes == nil {
				indexes = []unsmeta.IndexSpec{}
			}
			var parent any
			if doc.ParentID != "" {
				parent = doc.ParentID
			}
			collections = append(collections, map[string]any{"alias": alias, "collectionId": row.ID, "name": doc.Name, "description": doc.Description, "parentId": parent, "recordSchema": doc.RecordSchema, "indexes": indexes, "indexStatus": states, "retired": appCollectionRetired(doc.Retired), "revision": row.Revision, "archived": row.DeletedAt != 0, "updatedAt": row.UpdatedAt})
		}
		ids := make([]string, 0, len(collections))
		for _, item := range collections {
			ids = append(ids, item["collectionId"].(string))
		}
		auto, err := s.collectionAutoIndexes(ctx, ids, consoleSlowShapes)
		if err != nil {
			return err
		}
		for _, item := range collections {
			info := auto[item["collectionId"].(string)]
			item["autoIndexes"], item["slowShapes"], item["disabledAutoIndexSpecs"] = info.AutoIndexes, info.SlowShapes, info.DisabledSpecs
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(collections, func(i, j int) bool {
		if collections[i]["archived"] != collections[j]["archived"] {
			return !collections[i]["archived"].(bool)
		}
		return strings.ToLower(collections[i]["alias"].(string)) < strings.ToLower(collections[j]["alias"].(string))
	})
	return map[string]any{"appId": request.AppID, "collections": collections}, nil
}

// Use current grants, server-owned runtime aliases or the validated install
// manifest as alias evidence. An alias does not grant any data permissions.
func installedAppCollectionAliases(ctx context.Context, appID string) (map[string]string, error) {
	aliases := map[string]string{}
	ambiguous := map[string]bool{}
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, true, "app")
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		return nil, err
	}
	if err == nil {
		var app AppData
		if err := json.Unmarshal(row.Data, &app); err != nil {
			return nil, err
		}
		for _, grant := range app.Collections {
			if old := aliases[grant.CollectionID]; old != "" && old != grant.Alias {
				ambiguous[grant.CollectionID] = true
			}
			if ambiguous[grant.CollectionID] {
				aliases[grant.CollectionID] = ""
			} else {
				aliases[grant.CollectionID] = grant.Alias
			}
		}
	}
	var created []repo.UnsMeta
	if err := repo.GetUnsConn(ctx).WithContext(ctx).Select("id", "native_app_alias").
		Where("kind='collection' AND native_owner_app=? AND native_app_alias IS NOT NULL AND mount_id IS NULL", appID).
		Find(&created).Error; err != nil {
		return nil, err
	}
	for _, collection := range created {
		aliases[collection.ID] = collection.NativeAppAlias
	}
	installation, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	if errors.Is(err, repo.ErrNotFound) {
		return aliases, nil
	}
	if err != nil {
		return nil, err
	}
	var manifest struct {
		CloudCollections *struct {
			Collections []struct {
				CollectionID string `json:"collectionId"`
				Alias        string `json:"alias"`
			} `json:"collections"`
		} `json:"cloudCollections"`
		Metadata *struct {
			Namespace   string `json:"namespace"`
			Collections []struct {
				Key        string `json:"key"`
				Alias      string `json:"alias"`
				OwnedByApp bool   `json:"ownedByApp"`
			} `json:"collections"`
		} `json:"metadata"`
	}
	if len(installation.Manifest) == 0 {
		return aliases, nil
	}
	if err := json.Unmarshal(installation.Manifest, &manifest); err != nil {
		return nil, err
	}
	if manifest.CloudCollections != nil {
		for _, c := range manifest.CloudCollections.Collections {
			id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("native-cloud-import/"+appID+"/collection/"+c.CollectionID)).String()
			// Package ownership aliases remain authoritative when an administrator
			// later adds or renames a data grant for the same Collection.
			aliases[id] = c.Alias
		}
	}
	if manifest.Metadata != nil {
		for _, c := range manifest.Metadata.Collections {
			if c.OwnedByApp {
				id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("native-app-owned/"+appID+"/"+manifest.Metadata.Namespace+"/"+c.Key)).String()
				aliases[id] = c.Alias
			}
		}
	}
	return aliases, nil
}
