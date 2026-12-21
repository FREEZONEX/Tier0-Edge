package repo_test

import (
	"fmt"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestLocalSampleAppendBatchScopePreservesOrdinaryGuards(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	removed := stamp.Add(time.Second)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_meta(kind,id,data,created_at,updated_at,deleted_at)
		VALUES ('collection','local-sample-scope','{"name":"Local Sample scope"}',1,1,0);
		INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at)
		VALUES ('local-sample-scope','point','{}',1,1), ('local-sample-scope','other','{}',1,1)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_edge_sample_retention_delivery
		(event_id,collection_id,record_id,sample_time,generation,digest,admitted_at,confirmed_at,removed_at)
		VALUES ('local-sample-removed','local-sample-scope','point',?,pg_current_xact_id(),
		public.edge_sample_retention_digest('{}'::jsonb,''),now(),now(),now()),
		('local-sample-other-removed','local-sample-scope','other',?,pg_current_xact_id(),
		public.edge_sample_retention_digest('{}'::jsonb,''),now(),now(),now())`, removed, stamp).Error)
	const insert = `INSERT INTO public.uns_sample(collection_id,record_id,time,received_at,data)
		VALUES ('local-sample-scope',?,?,now(),'{}')`
	begin := func(tx *gorm.DB, parent string, from, to time.Time, want bool) {
		t.Helper()
		var enabled bool
		require.NoError(t, tx.Raw(`SELECT public.begin_local_sample_append_batch('local-sample-scope',?,?,?)`, parent, from, to).Scan(&enabled).Error)
		require.Equal(t, want, enabled)
	}
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		begin(tx, "missing", stamp, stamp, false)
		begin(tx, "point", stamp, removed, false)
		begin(tx, "point", stamp, stamp.Add(time.Millisecond), true)
		require.NoError(t, tx.Exec(insert, "point", stamp).Error)
		outside := tx.Exec(insert, "point", removed)
		require.NoError(t, outside.Error)
		require.Zero(t, outside.RowsAffected, "the accepted range must not suppress a tombstone outside the batch")
		other := tx.Exec(insert, "other", stamp)
		require.NoError(t, other.Error)
		require.Zero(t, other.RowsAffected, "an accepted Record must not bypass another Record's tombstone")
		require.NoError(t, tx.SavePoint("unscoped_parent").Error)
		var pgError *pgconn.PgError
		require.ErrorAs(t, tx.Exec(insert, "missing", stamp).Error, &pgError)
		require.Equal(t, "23503", pgError.Code, pgError.Message)
		require.NoError(t, tx.RollbackTo("unscoped_parent").Error)
		require.NoError(t, tx.Exec(`SELECT public.end_local_sample_append_batch()`).Error)
		var scope string
		require.NoError(t, tx.Raw(`SELECT COALESCE(current_setting('public.local_sample_batch_collection',true),'')`).Scan(&scope).Error)
		require.Empty(t, scope)
		return nil
	}))
	var count int64
	require.NoError(t, db.Table("public.uns_sample").Where("collection_id=?", "local-sample-scope").Count(&count).Error)
	require.EqualValues(t, 1, count)

	t.Run("ordinary role keeps the original guards", func(t *testing.T) {
		tx := db.Begin()
		require.NoError(t, tx.Error)
		defer tx.Rollback()
		role := fmt.Sprintf("sample_batch_writer_%d", time.Now().UnixNano())
		require.NoError(t, tx.Exec("CREATE ROLE "+role+" NOLOGIN NOSUPERUSER").Error)
		require.NoError(t, tx.Exec("GRANT USAGE ON SCHEMA public TO "+role).Error)
		require.NoError(t, tx.Exec("GRANT SELECT ON public.uns_meta,public.uns_storage_policy,public.uns_storage_inbound_collection TO "+role).Error)
		require.NoError(t, tx.Exec("GRANT INSERT ON public.uns_sample TO "+role).Error)
		require.NoError(t, tx.Exec("SET LOCAL ROLE "+role).Error)
		begin(tx, "point", stamp, stamp.Add(time.Millisecond), false)
		require.NoError(t, tx.Exec(`SELECT set_config('public.local_sample_batch_collection','local-sample-scope',true),
			set_config('public.local_sample_batch_record','missing',true),
			set_config('public.local_sample_batch_min_time',?,true),
			set_config('public.local_sample_batch_max_time',?,true)`, stamp.Format(time.RFC3339Nano), stamp.Format(time.RFC3339Nano)).Error)
		var pgError *pgconn.PgError
		require.ErrorAs(t, tx.Exec(insert, "missing", stamp).Error, &pgError)
		require.Equal(t, "23503", pgError.Code, pgError.Message)
	})
}

func TestSampleInsertValidatesReferencesAndRoutingBeforeConflict(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_meta(kind,id,data,created_at,updated_at,deleted_at) VALUES
		('collection','guard-line','{"name":"Guard line"}',1,1,0),
		('source','guard-live','{}',1,1,0),
		('source','guard-retired','{"schemaVersion":1}',1,1,1),
		('source','guard-deleted','{}',1,1,1)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at)
		VALUES ('guard-line','point','{}',1,1)`).Error)

	const insert = `INSERT INTO public.uns_sample(collection_id,record_id,source_id,time,received_at,data)
		VALUES (?, 'point', ?, ?, now(),'{}') ON CONFLICT DO NOTHING`
	now := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, db.Exec(insert, "guard-line", "guard-live", now).Error)
	require.NoError(t, db.Exec(insert, "guard-line", "guard-retired", now.Add(time.Millisecond)).Error)
	require.NoError(t, db.Exec(insert, "guard-line", nil, now.Add(2*time.Millisecond)).Error)

	checkRejection := func(t *testing.T, err error, state, message string) {
		t.Helper()
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, state, pgErr.Code)
		require.Contains(t, pgErr.Message, message)
	}
	checkRejection(t, db.Exec(insert, "missing", nil, now).Error, "23503", "missing collection")
	checkRejection(t, db.Exec(insert, "guard-line", "missing", now).Error, "23503", "missing source")
	checkRejection(t, db.Exec(insert, "guard-line", "guard-deleted", now).Error, "23503", "missing source")
	checkRejection(t, db.Exec("UPDATE public.uns_sample SET source_id='missing' WHERE collection_id='guard-line'").Error,
		"23503", "missing source")

	t.Run("routing table privileges", func(t *testing.T) {
		tx := db.Begin()
		require.NoError(t, tx.Error)
		defer tx.Rollback()
		role := fmt.Sprintf("guard_writer_%d", time.Now().UnixNano())
		require.NoError(t, tx.Exec("CREATE ROLE "+role).Error)
		require.NoError(t, tx.Exec("GRANT USAGE ON SCHEMA public TO "+role).Error)
		require.NoError(t, tx.Exec("GRANT SELECT ON public.uns_meta, public.uns_storage_policy TO "+role).Error)
		require.NoError(t, tx.Exec("GRANT INSERT ON public.uns_sample TO "+role).Error)
		require.NoError(t, tx.Exec("SET LOCAL ROLE "+role).Error)
		checkRejection(t, tx.Exec(insert, "guard-line", nil, now.Add(time.Second)).Error, "42501", "permission denied")
	})

	// On Timescale this is the physical chunk. Direct writes there do not
	// execute the parent's statement trigger, but must take the same metadata gate.
	t.Run("physical table metadata gate", func(t *testing.T) {
		var physical string
		require.NoError(t, db.Raw(`SELECT format('%I.%I', n.nspname, c.relname)
			FROM public.uns_sample s JOIN pg_class c ON c.oid=s.tableoid
			JOIN pg_namespace n ON n.oid=c.relnamespace WHERE s.collection_id='guard-line' LIMIT 1`).
			Scan(&physical).Error)
		require.NotEmpty(t, physical)
		tx := db.Begin()
		require.NoError(t, tx.Error)
		defer tx.Rollback()
		require.NoError(t, tx.Exec("INSERT INTO "+physical+
			"(collection_id,record_id,time,received_at,data) VALUES ('guard-line','point',?,now(),'{}')",
			now.Add(time.Second)).Error)
		var exclusive bool
		require.NoError(t, db.Raw("SELECT pg_try_advisory_xact_lock(814206108)").Scan(&exclusive).Error)
		require.False(t, exclusive)
	})

	// A receiver can create mirrored data, while a writer must reject every
	// attempted write to the mirror, including a duplicate under a hidden row.
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL public.sync_write='on'").Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE public.uns_meta SET mount_id='guard-mount' WHERE kind='collection' AND id='guard-line'").Error
	}))
	checkRejection(t, db.Exec(insert, "guard-line", nil, now).Error, "42501", "read-only")
	t.Run("row security and receiver authorization", func(t *testing.T) {
		var super bool
		require.NoError(t, db.Raw("SELECT rolsuper FROM pg_roles WHERE rolname=session_user").Scan(&super).Error)
		if !super {
			t.Skip("changing session authorization for a non-owner requires a test database superuser")
		}
		for _, tc := range []struct {
			name           string
			hideCollection bool
			flag           string
		}{
			{"hidden", true, "off"},
			{"hidden with forged bypass", true, "on"},
			{"visible with forged bypass", false, "on"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tx := db.Begin()
				require.NoError(t, tx.Error)
				defer tx.Rollback()
				role := fmt.Sprintf("guard_writer_%d", time.Now().UnixNano())
				require.NoError(t, tx.Exec("CREATE ROLE "+role).Error)
				require.NoError(t, tx.Exec("GRANT USAGE ON SCHEMA public TO "+role).Error)
				require.NoError(t, tx.Exec("GRANT SELECT ON public.uns_meta TO "+role).Error)
				require.NoError(t, tx.Exec("GRANT INSERT ON public.uns_sample TO "+role).Error)
				if tc.hideCollection {
					require.NoError(t, tx.Exec("ALTER TABLE public.uns_meta ENABLE ROW LEVEL SECURITY").Error)
				}
				require.NoError(t, tx.Exec("SET LOCAL SESSION AUTHORIZATION "+role).Error)
				require.NoError(t, tx.Exec("SELECT set_config('public.sync_write', ?, true)", tc.flag).Error)
				var visible int
				require.NoError(t, tx.Raw("SELECT count(*) FROM public.uns_meta WHERE id='guard-line'").Scan(&visible).Error)
				require.Equal(t, tc.hideCollection, visible == 0)
				checkRejection(t, tx.Exec(insert, "guard-line", nil, now).Error, "42501", "read-only")
			})
		}
	})
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL public.sync_write='on'").Error; err != nil {
			return err
		}
		if err := tx.Exec(insert, "guard-line", "guard-live", now.Add(4*time.Millisecond)).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE public.uns_meta SET mount_id=NULL WHERE kind='collection' AND id='guard-line'").Error
	}))

	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", Revision: 1, CenterID: "center", UpdatedAt: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "all", CollectionIDs: []string{}}))
	checkRejection(t, db.Exec(insert, "guard-line", nil, now).Error, "23514", "COLLECTION_STORAGE_UNSUPPORTED")

	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	require.NoError(t, tx.Exec("SET LOCAL public.collection_storage_write='guard-line'").Error)
	require.NoError(t, tx.Exec(insert, "guard-line", "guard-live", now.Add(3*time.Millisecond)).Error)
	checkRejection(t, tx.Exec(insert, "guard-line", "missing", now).Error, "23503", "missing source")
}

// Center batch validation is available only to the actual table owner or a
// superuser login. A downgraded role and forged scope retain the original guards.
func TestFleetSampleBatchScopeKeepsDatabaseRoleBoundary(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_meta(kind,id,data,created_at,updated_at,deleted_at,origin_node_id) VALUES
 ('collection','fleet-scope-live','{"name":"Scope live"}',1,1,0,'scope-node'),
 ('collection','fleet-scope-deleted','{"name":"Scope deleted"}',1,1,0,'');
 INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at) VALUES
 ('fleet-scope-live','point','{}',1,1),('fleet-scope-live','retired','{}',1,1),
 ('fleet-scope-live','mutate-source','{}',1,1),('fleet-scope-deleted','point','{}',1,1);
 UPDATE public.uns_meta SET deleted_at=1 WHERE id='fleet-scope-deleted'`).Error)
	require.NoError(t, db.Create(&repo.StorageInboundCollection{NodeID: "scope-node", CollectionID: "scope-origin", TargetCollectionID: "fleet-scope-live", SourceRevision: 1, TargetRevision: 1}).Error)
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_edge_sample_retention_delivery
 (event_id,collection_id,record_id,sample_time,generation,digest,admitted_at,confirmed_at,removed_at)
 VALUES ('fleet-scope-retired','fleet-scope-live','retired',?,pg_current_xact_id(),
 public.edge_sample_retention_digest('{}'::jsonb,''),now(),now(),now())`, stamp).Error)
	require.NoError(t, db.Exec(`CREATE FUNCTION public.fleet_scope_mutate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 IF NEW.record_id='mutate-source' THEN NEW.source_id:='missing-source';
 ELSIF NEW.record_id='mutate-time' THEN
  NEW.record_id:='retired';
  SELECT sample_time INTO NEW.time FROM public.uns_edge_sample_retention_delivery WHERE event_id='fleet-scope-retired';
 END IF;
 RETURN NEW; END $$;
 CREATE TRIGGER aaaa_fleet_scope_mutate BEFORE INSERT ON public.uns_sample
 FOR EACH ROW EXECUTE FUNCTION public.fleet_scope_mutate()`).Error)
	checkCode := func(t *testing.T, err error, code string) {
		t.Helper()
		var pg *pgconn.PgError
		require.ErrorAs(t, err, &pg)
		require.Equal(t, code, pg.Code)
	}
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		var owner bool
		require.NoError(t, tx.Raw("SELECT public.fleet_sample_batch_owner()").Scan(&owner).Error)
		require.True(t, owner, "testkit's migration login owns the actual guarded tables")
		var scope struct{ Previous *string }
		require.NoError(t, tx.Raw("SELECT public.begin_fleet_sample_insert('fleet-scope-live','scope-node') AS previous").Scan(&scope).Error)
		require.NotNil(t, scope.Previous)
		require.NoError(t, tx.SavePoint("source_scope_rejection").Error)
		checkCode(t, tx.Exec(`INSERT INTO public.uns_sample(collection_id,record_id,time,received_at,data)
 VALUES ('fleet-scope-live','mutate-source',?,now(),'{}')`, stamp).Error, "23503")
		require.NoError(t, tx.RollbackTo("source_scope_rejection").Error)
		insert := tx.Exec(`INSERT INTO public.uns_sample(collection_id,record_id,time,received_at,data)
 VALUES ('fleet-scope-live','mutate-time',?,now(),'{}')`, stamp.Add(time.Second))
		require.NoError(t, insert.Error)
		require.Zero(t, insert.RowsAffected, "the real final NEW key still encounters its retention tombstone")
		return nil
	}))
	t.Run("entry unavailable", func(t *testing.T) {
		tx := db.Begin()
		require.NoError(t, tx.Error)
		defer tx.Rollback()
		require.NoError(t, tx.Exec("ALTER FUNCTION public.begin_fleet_sample_insert(text,text) RENAME TO unavailable_fleet_sample_insert").Error)
		bound := repo.WithCollectionReplicaWriter(tx.Statement.Context, repo.StorageInboundCollection{NodeID: "scope-node", TargetCollectionID: "fleet-scope-live"})
		keys, err := repo.InsertFleetSamples(tx.WithContext(bound), []repo.UnsSample{{CollectionID: "fleet-scope-live", RecordID: "point", Time: stamp.Add(3 * time.Second), ReceivedAt: stamp, Data: []byte("{}")}})
		require.NoError(t, err, "an unavailable optimization capability retains the original insert path")
		require.Len(t, keys, 1)
	})

	var super bool
	require.NoError(t, db.Raw("SELECT rolsuper FROM pg_roles WHERE rolname=session_user").Scan(&super).Error)
	if !super {
		t.Log("owner path verified; session-authorization emulation requires the standard bundled superuser login")
		return
	}
	for _, sessionAuth := range []bool{false, true} {
		name := "set role"
		if sessionAuth {
			name = "set session authorization"
		}
		t.Run(name, func(t *testing.T) {
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			role := fmt.Sprintf("fleet_scope_reader_%d", time.Now().UnixNano())
			require.NoError(t, tx.Exec("CREATE ROLE "+role+" NOLOGIN NOSUPERUSER").Error)
			require.NoError(t, tx.Exec("GRANT USAGE ON SCHEMA public TO "+role).Error)
			require.NoError(t, tx.Exec("GRANT SELECT ON public.uns_meta,public.uns_storage_policy,public.uns_storage_inbound_collection TO "+role).Error)
			require.NoError(t, tx.Exec("GRANT INSERT,SELECT ON public.uns_sample TO "+role).Error)
			require.NoError(t, tx.Exec("GRANT TRIGGER ON public.uns_meta,public.uns_sample TO "+role).Error)
			require.NoError(t, tx.Exec("CREATE POLICY fleet_scope_meta_read ON public.uns_meta FOR SELECT TO "+role+" USING(true)").Error)
			require.NoError(t, tx.Exec("CREATE POLICY fleet_scope_sample_write ON public.uns_sample FOR INSERT TO "+role+" WITH CHECK(true)").Error)
			if sessionAuth {
				require.NoError(t, tx.Exec("SET LOCAL SESSION AUTHORIZATION "+role).Error)
			} else {
				require.NoError(t, tx.Exec("SET LOCAL ROLE "+role).Error)
			}
			var callable bool
			require.NoError(t, tx.Raw("SELECT has_function_privilege(current_user,'public.begin_fleet_sample_insert(text,text)','EXECUTE')").Scan(&callable).Error)
			require.False(t, callable, "mere data/TRIGGER grants cannot call the trusted entry")
			bound := repo.WithCollectionReplicaWriter(tx.Statement.Context, repo.StorageInboundCollection{NodeID: "scope-node", TargetCollectionID: "fleet-scope-live"})
			keys, err := repo.InsertFleetSamples(tx.WithContext(bound), []repo.UnsSample{{CollectionID: "fleet-scope-live", RecordID: "point", Time: stamp.Add(2 * time.Second), ReceivedAt: stamp, Data: []byte("{}")}})
			require.NoError(t, err, "a normal non-owner backend retains the original INSERT fallback")
			require.Len(t, keys, 1)
			require.NoError(t, tx.SavePoint("forged_superuser").Error)
			checkCode(t, tx.Exec("SELECT set_config('is_superuser','on',true)").Error, "55P02")
			require.NoError(t, tx.RollbackTo("forged_superuser").Error)
			// Also exercise the owner+effective-role gate even if EXECUTE was
			// accidentally granted later. These grants are rolled back below.
			if sessionAuth {
				require.NoError(t, tx.Exec("RESET SESSION AUTHORIZATION").Error)
			} else {
				require.NoError(t, tx.Exec("RESET ROLE").Error)
			}
			require.NoError(t, tx.Exec("GRANT EXECUTE ON FUNCTION public.fleet_sample_batch_owner(),public.begin_fleet_sample_insert(text,text) TO "+role).Error)
			if sessionAuth {
				require.NoError(t, tx.Exec("SET LOCAL SESSION AUTHORIZATION "+role).Error)
			} else {
				require.NoError(t, tx.Exec("SET LOCAL ROLE "+role).Error)
			}
			var owner bool
			require.NoError(t, tx.Raw("SELECT public.fleet_sample_batch_owner()").Scan(&owner).Error)
			require.False(t, owner)
			var scope struct{ Previous *string }
			require.NoError(t, tx.Raw("SELECT public.begin_fleet_sample_insert('fleet-scope-live','scope-node') AS previous").Scan(&scope).Error)
			require.Nil(t, scope.Previous, "SECURITY DEFINER must not confuse its own role with the caller")
			require.NoError(t, tx.Exec("SELECT set_config('public.fleet_sample_collection','fleet-scope-deleted',true)").Error)
			checkCode(t, tx.Exec(`INSERT INTO public.uns_sample(collection_id,record_id,time,received_at,data)
 VALUES ('fleet-scope-deleted','point',?,now(),'{}')`, stamp.Add(time.Second)).Error, "23503")
		})
	}
	t.Run("non-owner pinned batch with RLS", func(t *testing.T) {
		rollback := fmt.Errorf("rollback role fixture")
		err := repo.NewUnsMetaRepo(db).SampleWriteTransaction(db.Statement.Context, func(tx *gorm.DB) error {
			// Timescale rejects RLS while its columnstore option is enabled.
			// This rolled-back fixture exercises the supported row-store RLS path.
			var timescale bool
			require.NoError(t, tx.Raw("SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='timescaledb')").Scan(&timescale).Error)
			if timescale {
				require.NoError(t, tx.Exec("SELECT remove_compression_policy('public.uns_sample'::regclass,if_exists=>true)").Error)
				require.NoError(t, tx.Exec("ALTER TABLE public.uns_sample SET (timescaledb.compress=false)").Error)
			}
			role := fmt.Sprintf("fleet_scope_batch_%d", time.Now().UnixNano())
			require.NoError(t, tx.Exec("CREATE ROLE "+role+" NOLOGIN NOSUPERUSER").Error)
			require.NoError(t, tx.Exec("GRANT USAGE ON SCHEMA public TO "+role).Error)
			require.NoError(t, tx.Exec("GRANT SELECT ON public.uns_meta,public.uns_storage_policy,public.uns_storage_inbound_collection TO "+role).Error)
			require.NoError(t, tx.Exec("GRANT INSERT,SELECT ON public.uns_sample TO "+role).Error)
			require.NoError(t, tx.Exec("CREATE POLICY fleet_scope_batch_read ON public.uns_meta FOR SELECT TO "+role+" USING(true)").Error)
			require.NoError(t, tx.Exec("ALTER TABLE public.uns_sample ENABLE ROW LEVEL SECURITY").Error)
			require.NoError(t, tx.Exec("CREATE POLICY fleet_scope_batch_insert ON public.uns_sample FOR INSERT TO "+role+" WITH CHECK(true)").Error)
			require.NoError(t, tx.Exec("CREATE POLICY fleet_scope_batch_select ON public.uns_sample FOR SELECT TO "+role+" USING(true)").Error)
			require.NoError(t, tx.Exec("SET LOCAL ROLE "+role).Error)
			var active bool
			require.NoError(t, tx.Raw("SELECT pg_catalog.row_security_active('public.uns_sample'::regclass)").Scan(&active).Error)
			require.True(t, active)
			bound := repo.WithCollectionReplicaWriter(tx.Statement.Context, repo.StorageInboundCollection{NodeID: "scope-node", TargetCollectionID: "fleet-scope-live"})
			rows := make([]repo.UnsSample, repo.MaxCollectionStorageSampleBatch)
			for i := range rows {
				rows[i] = repo.UnsSample{CollectionID: "fleet-scope-live", RecordID: "point", Time: stamp.Add(4*time.Second + time.Duration(i)*time.Millisecond), ReceivedAt: stamp, Data: []byte("{}")}
			}
			keys, err := repo.InsertFleetSamples(tx.WithContext(bound), rows)
			require.NoError(t, err, "a pinned multi-row receiver must use its normal INSERT fallback when RLS forbids COPY")
			require.Len(t, keys, repo.MaxCollectionStorageSampleBatch)
			return rollback
		})
		require.ErrorIs(t, err, rollback)
	})
	t.Run("actual non-superuser owner", func(t *testing.T) {
		tx := db.Begin()
		require.NoError(t, tx.Error)
		defer tx.Rollback()
		role := fmt.Sprintf("fleet_scope_owner_%d", time.Now().UnixNano())
		require.NoError(t, tx.Exec("CREATE ROLE "+role+" NOLOGIN NOSUPERUSER").Error)
		require.NoError(t, tx.Exec("GRANT USAGE ON SCHEMA public TO "+role).Error)
		require.NoError(t, tx.Exec("ALTER TABLE public.uns_meta OWNER TO "+role).Error)
		require.NoError(t, tx.Exec("ALTER TABLE public.uns_sample OWNER TO "+role).Error)
		require.NoError(t, tx.Exec("GRANT EXECUTE ON FUNCTION public.fleet_sample_batch_owner(),public.begin_fleet_sample_insert(text,text) TO "+role).Error)
		require.NoError(t, tx.Exec("SET LOCAL SESSION AUTHORIZATION "+role).Error)
		var owner bool
		require.NoError(t, tx.Raw("SELECT public.fleet_sample_batch_owner()").Scan(&owner).Error)
		require.True(t, owner)
		var scope struct{ Previous *string }
		require.NoError(t, tx.Raw("SELECT public.begin_fleet_sample_insert('fleet-scope-live','scope-node') AS previous").Scan(&scope).Error)
		require.NotNil(t, scope.Previous)
	})
}

func TestFleetRecordUpdateScopeKeepsRolesAndFinalKeys(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO public.uns_meta(kind,id,data,created_at,updated_at,deleted_at,origin_node_id) VALUES
 ('collection','record-scope-live','{"name":"Record live"}',1,1,0,'record-node'),
 ('collection','record-scope-mirror','{"name":"Record mirror"}',1,1,0,'');
 INSERT INTO public.uns_record(collection_id,id,data,revision,created_at,updated_at) VALUES
 ('record-scope-live','point','{}',1,1,1),('record-scope-mirror','point','{}',1,1,1);
 SET LOCAL public.sync_write='on';
 UPDATE public.uns_meta SET mount_id='record-mount' WHERE id='record-scope-mirror'`).Error
	}))
	origin := repo.StorageInboundCollection{NodeID: "record-node", CollectionID: "record-origin", TargetCollectionID: "record-scope-live", SourceRevision: 1, TargetRevision: 1}
	require.NoError(t, db.Create(&origin).Error)
	bound := func(tx *gorm.DB) *gorm.DB {
		return tx.WithContext(repo.WithCollectionReplicaWriter(tx.Statement.Context, origin))
	}
	readScope := func(tx *gorm.DB) string {
		var value string
		require.NoError(t, tx.Raw("SELECT COALESCE(current_setting('public.fleet_record_collection',true),'')").Scan(&value).Error)
		return value
	}
	for _, previous := range []string{"", "outer-scope"} {
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			require.NoError(t, tx.Exec("SELECT set_config('public.fleet_record_collection',?,true)", previous).Error)
			require.NoError(t, repo.WithFleetRecordUpdateScope(bound(tx), origin.TargetCollectionID, func() error {
				require.Equal(t, origin.TargetCollectionID, readScope(tx))
				require.NoError(t, tx.Exec(`UPDATE public.uns_record SET data='{"value":1}',revision=revision+1 WHERE collection_id='record-scope-live' AND id='point'`).Error)
				require.NoError(t, repo.WithFleetRecordUpdateScope(bound(tx), origin.TargetCollectionID, func() error {
					require.Equal(t, origin.TargetCollectionID, readScope(tx))
					return tx.Exec(`UPDATE public.uns_record SET data='{"value":2}',revision=revision+1 WHERE collection_id='record-scope-live' AND id='point'`).Error
				}))
				require.Equal(t, origin.TargetCollectionID, readScope(tx))
				return nil
			}))
			require.Equal(t, previous, readScope(tx), "empty and nested outer scopes must be restored before other local writes")
			return nil
		}))
	}
	var changes int64
	require.NoError(t, db.Table("uns_record_change").Where("collection_id='record-scope-live'").Count(&changes).Error)
	require.EqualValues(t, 5, changes, "all four real UPDATEs still produce CDC")
	t.Run("unavailable entry", func(t *testing.T) {
		tx := db.Begin()
		defer tx.Rollback()
		require.NoError(t, tx.Exec("ALTER FUNCTION public.begin_fleet_record_updates(text,text) RENAME TO unavailable_fleet_record_updates").Error)
		called := false
		require.NoError(t, repo.WithFleetRecordUpdateScope(bound(tx), origin.TargetCollectionID, func() error { called = true; return nil }))
		require.True(t, called)
		require.Empty(t, readScope(tx))
	})
	checkCode := func(err error, code string) {
		var pg *pgconn.PgError
		require.ErrorAs(t, err, &pg)
		require.Equal(t, code, pg.Code)
	}
	require.NoError(t, db.Exec(`CREATE FUNCTION public.fleet_record_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 IF NEW.data->>'move'='collection' THEN NEW.collection_id:='record-scope-mirror';
 ELSIF NEW.data->>'move'='identity' THEN NEW.id:='locked'; END IF;
 RETURN NEW; END $$;
 CREATE TRIGGER a_fleet_record_rewrite BEFORE UPDATE ON public.uns_record FOR EACH ROW EXECUTE FUNCTION public.fleet_record_rewrite()`).Error)
	holder := db.Begin()
	defer holder.Rollback()
	require.NoError(t, repo.LockUnsRecords(holder, repo.UnsRecordLock{CollectionID: origin.TargetCollectionID, RecordID: "locked"}))
	for move, code := range map[string]string{"collection": "42501", "identity": "55P03"} {
		tx := db.Begin()
		require.NoError(t, tx.SavePoint("scope_attempt").Error)
		err := repo.WithFleetRecordUpdateScope(bound(tx), origin.TargetCollectionID, func() error {
			return tx.Exec(`UPDATE public.uns_record SET data=jsonb_build_object('move',?::text) WHERE collection_id='record-scope-live' AND id='point'`, move).Error
		})
		checkCode(err, code)
		require.NoError(t, tx.RollbackTo("scope_attempt").Error)
		require.Empty(t, readScope(tx), "a failed scope is restored by its enclosing savepoint rollback")
		tx.Rollback()
	}
	holder.Rollback()
	var super bool
	require.NoError(t, db.Raw("SELECT rolsuper FROM pg_roles WHERE rolname=session_user").Scan(&super).Error)
	if !super {
		return
	}
	for _, sessionAuth := range []bool{false, true} {
		tx := db.Begin()
		role := fmt.Sprintf("fleet_record_role_%d", time.Now().UnixNano())
		require.NoError(t, tx.Exec("CREATE ROLE "+role+" NOLOGIN NOSUPERUSER").Error)
		require.NoError(t, tx.Exec("GRANT USAGE ON SCHEMA public TO "+role).Error)
		require.NoError(t, tx.Exec("GRANT SELECT ON public.uns_meta,public.uns_storage_policy,public.uns_storage_inbound_collection TO "+role).Error)
		require.NoError(t, tx.Exec("GRANT SELECT,UPDATE ON public.uns_record TO "+role).Error)
		require.NoError(t, tx.Exec("GRANT INSERT ON public.uns_record_change TO "+role).Error)
		require.NoError(t, tx.Exec("GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO "+role).Error)
		require.NoError(t, tx.Exec("CREATE POLICY fleet_record_meta_read ON public.uns_meta FOR SELECT TO "+role+" USING(true)").Error)
		require.NoError(t, tx.Exec("CREATE POLICY fleet_record_read ON public.uns_record FOR SELECT TO "+role+" USING(true)").Error)
		require.NoError(t, tx.Exec("CREATE POLICY fleet_record_write ON public.uns_record FOR UPDATE TO "+role+" USING(true) WITH CHECK(true)").Error)
		if sessionAuth {
			require.NoError(t, tx.Exec("SET LOCAL SESSION AUTHORIZATION "+role).Error)
		} else {
			require.NoError(t, tx.Exec("SET LOCAL ROLE "+role).Error)
		}
		require.NoError(t, repo.WithFleetRecordUpdateScope(bound(tx), origin.TargetCollectionID, func() error {
			return tx.Exec(`UPDATE public.uns_record SET data='{"value":3}' WHERE collection_id='record-scope-live' AND id='point'`).Error
		}))
		require.NoError(t, tx.Exec("SELECT set_config('public.fleet_record_collection','record-scope-mirror',true)").Error)
		checkCode(tx.Exec(`UPDATE public.uns_record SET data='{"value":4}' WHERE collection_id='record-scope-mirror' AND id='point'`).Error, "42501")
		tx.Rollback()
	}
}

func TestFleetSample10240CopyReceiptsProofAndFallback(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_meta(kind,id,data,created_at,updated_at,deleted_at,origin_node_id)
 VALUES ('collection','fleet-large','{"name":"Large"}',1,1,0,'large-node');
 INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at) VALUES ('fleet-large','point','{}',1,1)`).Error)
	origin := repo.StorageInboundCollection{NodeID: "large-node", CollectionID: "large-origin", TargetCollectionID: "fleet-large", SourceRevision: 1, TargetRevision: 1}
	require.NoError(t, db.Create(&origin).Error)
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	rows := make([]repo.UnsSample, repo.MaxCollectionStorageSampleBatch)
	receipts := make([]repo.FleetSampleReceipt, len(rows))
	expected := make([]repo.FleetSampleProofInput, len(rows))
	times := make([]time.Time, len(rows))
	locks := make([]repo.UnsRecordLock, len(rows))
	for i := range rows {
		times[i] = stamp.Add(time.Duration(i) * time.Millisecond)
		rows[i] = repo.UnsSample{CollectionID: "fleet-large", RecordID: "point", Time: times[i], ReceivedAt: stamp, Data: []byte("{}")}
		event := fmt.Sprintf("large-node/event-%d", i)
		receipts[i] = repo.FleetSampleReceipt{EventID: event, PayloadHash: event, CommittedAt: stamp.UnixMilli()}
		expected[i] = repo.FleetSampleProofInput{EventID: event, Hash: event, RecordID: "point", SampleTime: times[i], Sample: map[string]any{}}
		locks[i] = repo.UnsRecordLock{CollectionID: "fleet-large", RecordID: fmt.Sprintf("lock-%d", i)}
	}
	locks[0].RecordID = "point" // cover the actual row and the full distinct-lock capacity
	require.NoError(t, repo.NewUnsMetaRepo(db).SampleWriteTransaction(db.Statement.Context, func(tx *gorm.DB) error {
		require.NoError(t, repo.PrepareFleetSampleWrites(tx, times...))
		require.NoError(t, repo.LockUnsRecords(tx, locks...))
		bound := tx.WithContext(repo.WithCollectionReplicaWriter(tx.Statement.Context, origin))
		keys, err := repo.InsertFleetSamples(bound, rows)
		require.NoError(t, err)
		require.Nil(t, keys, "new large input must take the real pinned COPY path")
		require.NoError(t, repo.InsertFleetSampleReceipts(tx, receipts))
		proofs, err := repo.FleetSampleProofs(tx, "fleet-large", expected)
		require.NoError(t, err)
		require.Len(t, proofs, len(rows))
		keys, err = repo.InsertFleetSamples(bound, rows)
		require.NoError(t, err)
		require.Empty(t, keys, "COPY identity conflict falls back to one JSON argument without overwriting any point")
		expected[0].Sample = map[string]any{"changed": true}
		proofs, err = repo.FleetSampleProofs(tx, "fleet-large", expected[:1])
		require.NoError(t, err)
		require.Empty(t, proofs, "proof must compare actual stored contents")
		return nil
	}))
	// A plain transaction has no pinned COPY connection. A conflict in the last
	// physical INSERT part must roll back receipts from every preceding part.
	for i := range receipts[:len(receipts)-1] {
		receipts[i].EventID = fmt.Sprintf("fallback/event-%d", i)
	}
	err := db.Transaction(func(tx *gorm.DB) error { return repo.InsertFleetSampleReceipts(tx, receipts) })
	var conflict *pgconn.PgError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "23505", conflict.Code)
	var count int64
	require.NoError(t, db.Table("uns_collection_storage_receipt").Count(&count).Error)
	require.EqualValues(t, len(rows), count)
}
