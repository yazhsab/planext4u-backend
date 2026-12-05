//go:build linux || darwin

package main

import (
	"context"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

const workerGroup = "planext4u_media_bound_photo_erasure_runtime"

var loginRole = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

func databaseConfig(dsn []byte, login string) (*pgxpool.Config, error) {
	value := strings.TrimSpace(string(dsn))
	uri, err := url.Parse(value)
	if err != nil || uri.User == nil || uri.Path == "" || uri.Path == "/" ||
		(uri.Scheme != "postgres" && uri.Scheme != "postgresql") ||
		uri.User.Username() != login || !loginRole.MatchString(login) || login == workerGroup {
		return nil, errWorkerUnavailable
	}
	settings, err := pgxpool.ParseConfig(value)
	if err != nil || settings.ConnConfig.User != login || settings.ConnConfig.Database != strings.TrimPrefix(uri.Path, "/") {
		return nil, errWorkerUnavailable
	}
	for _, parameter := range []string{"role", "session_authorization", "options"} {
		if _, exists := settings.ConnConfig.RuntimeParams[parameter]; exists {
			return nil, errWorkerUnavailable
		}
	}
	settings.ConnConfig.ConnectTimeout = 5 * time.Second
	settings.ConnConfig.RuntimeParams["application_name"] = "media-bound-photo-erasure"
	settings.ConnConfig.RuntimeParams["search_path"] = "pg_catalog"
	settings.MaxConns, settings.MinConns, settings.MinIdleConns = 2, 0, 0
	settings.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		return initializeWorkerRole(ctx, conn, login)
	}
	return settings, nil
}

func openWorkerDatabase(ctx context.Context, cfg config, dsn []byte) (*pgxpool.Pool, error) {
	settings, err := databaseConfig(dsn, cfg.databaseLogin)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, settings)
	if err != nil {
		return nil, errWorkerUnavailable
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, errWorkerUnavailable
	}
	return pool, nil
}

func initializeWorkerRole(ctx context.Context, conn *pgx.Conn, login string) error {
	var exact bool
	err := conn.QueryRow(ctx, `SELECT session_user=$1::name AND current_user=$1::name AND EXISTS (
		SELECT 1 FROM pg_roles l JOIN pg_roles g ON g.rolname=$2
		WHERE l.rolname=$1 AND l.rolcanlogin AND NOT g.rolcanlogin
		  AND NOT (l.rolinherit OR l.rolsuper OR l.rolcreaterole OR l.rolcreatedb OR l.rolreplication OR l.rolbypassrls
		    OR g.rolinherit OR g.rolsuper OR g.rolcreaterole OR g.rolcreatedb OR g.rolreplication OR g.rolbypassrls)
		  AND EXISTS (SELECT 1 FROM pg_auth_members a WHERE a.member=l.oid AND a.roleid=g.oid
		    AND a.set_option AND NOT a.inherit_option AND NOT a.admin_option)
		  AND NOT EXISTS (SELECT 1 FROM pg_auth_members a WHERE a.member=g.oid OR
		    (a.member=l.oid AND (a.roleid<>g.oid OR a.inherit_option OR a.admin_option OR NOT a.set_option)))
		  AND NOT EXISTS (SELECT 1 FROM pg_database d WHERE d.datname=current_database() AND d.datdba IN (l.oid,g.oid))
		  AND NOT has_schema_privilege(l.oid,'media','CREATE') AND NOT has_schema_privilege(g.oid,'media','CREATE')
		  AND NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		    WHERE n.nspname='media' AND c.relkind IN ('r','p','v','m','f') AND
		      (has_table_privilege(l.oid,c.oid,'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')
		        OR has_table_privilege(g.oid,c.oid,'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')
		        OR has_any_column_privilege(l.oid,c.oid,'SELECT,INSERT,UPDATE,REFERENCES')
		        OR has_any_column_privilege(g.oid,c.oid,'SELECT,INSERT,UPDATE,REFERENCES')))
		  AND NOT EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
		    WHERE n.nspname='media' AND p.prorettype<>'pg_catalog.trigger'::regtype AND
		      (has_function_privilege(l.oid,p.oid,'EXECUTE') OR
		      (has_function_privilege(g.oid,p.oid,'EXECUTE') AND
		      (p.proname,pg_catalog.oidvectortypes(p.proargtypes)) NOT IN (
		        ('bound_delivery_photo_erasure_ready','uuid, text, uuid, text, uuid, text'),
		        ('claim_bound_delivery_photo_erasure','uuid, text, uuid, text, uuid, integer'),
		        ('authorize_bound_delivery_photo_erasure_job','uuid, uuid, integer'),
		        ('finish_bound_delivery_photo_erasure','uuid, uuid, integer, text, text, text, text, text'),
		        ('bound_delivery_photo_restore_scope_available','uuid, text'),
 ('bound_delivery_photo_restore_guards_ready',''),
		        ('bound_delivery_photo_restore_checkpoint_ready','uuid, text, uuid, text, uuid, text, bigint, text, text, uuid'))))))`,
		login, workerGroup).Scan(&exact)
	if err != nil || !exact {
		return errWorkerUnavailable
	}
	if _, err := conn.Exec(ctx, `SET ROLE planext4u_media_bound_photo_erasure_runtime`); err != nil {
		return errWorkerUnavailable
	}
	err = conn.QueryRow(ctx, `SELECT session_user=$1::name AND current_user=$2::name
		AND COALESCE(has_function_privilege(current_user,to_regprocedure(
		  'media.claim_bound_delivery_photo_erasure(uuid,text,uuid,text,uuid,integer)'),'EXECUTE'),false)
		AND COALESCE(has_function_privilege(current_user,to_regprocedure(
		  'media.authorize_bound_delivery_photo_erasure_job(uuid,uuid,integer)'),'EXECUTE'),false)
		AND COALESCE(has_function_privilege(current_user,to_regprocedure(
		  'media.finish_bound_delivery_photo_erasure(uuid,uuid,integer,text,text,text,text,text)'),'EXECUTE'),false)
		AND COALESCE(has_function_privilege(current_user,to_regprocedure(
		  'media.bound_delivery_photo_restore_checkpoint_ready(uuid,text,uuid,text,uuid,text,bigint,text,text,uuid)'),'EXECUTE'),false)`,
		login, workerGroup).Scan(&exact)
	if err != nil || !exact {
		return errWorkerUnavailable
	}
	return nil
}

func checkOwner(ctx context.Context, pool *pgxpool.Pool, state *startupState) error {
	repo, err := media.NewPostgresRepository(pool)
	if err != nil || repo.PhotoRestoreCheckpointReady(ctx, state.checkpoint) != nil {
		return errWorkerUnavailable
	}
	c := state.checkpoint
	var ready bool
	err = pool.QueryRow(ctx, `SELECT current_user='planext4u_media_bound_photo_erasure_runtime'
		AND media.bound_delivery_photo_erasure_ready($1,$2,$3,$4,$5,$6)`,
		c.TenantID, c.Country, c.NamespaceID, c.DescriptorSHA256, c.JournalID, c.JournalDescriptorSHA256).Scan(&ready)
	if err != nil || !ready {
		return errWorkerUnavailable
	}
	return nil
}
