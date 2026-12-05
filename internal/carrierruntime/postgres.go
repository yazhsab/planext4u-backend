// Package carrierruntime implements the isolated database perimeter for carrier ingress processes.
package carrierruntime

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	platformconfig "github.com/yazhsab/planext4u-backend/internal/platform/config"
)

var ErrUnavailable = errors.New("isolated carrier runtime unavailable")

type DatabaseAuthority struct {
	Role        string
	Procedure   string
	Application string
}

var loginPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

func DatabaseConfig(dsn []byte, environment platformconfig.Environment, authority DatabaseAuthority) (*pgxpool.Config, error) {
	if !loginPattern.MatchString(authority.Role) || authority.Procedure == "" || authority.Application == "" {
		return nil, ErrUnavailable
	}
	value := strings.TrimSpace(string(dsn))
	uri, err := url.Parse(value)
	if err != nil || (uri.Scheme != "postgres" && uri.Scheme != "postgresql") || uri.User == nil ||
		uri.Hostname() == "" || uri.Port() == "" || uri.Path == "" || uri.Path == "/" || uri.Fragment != "" {
		return nil, ErrUnavailable
	}
	login := uri.User.Username()
	password, hasPassword := uri.User.Password()
	if !loginPattern.MatchString(login) || login == authority.Role || !hasPassword || password == "" {
		return nil, ErrUnavailable
	}
	options, err := url.ParseQuery(uri.RawQuery)
	if err != nil {
		return nil, ErrUnavailable
	}
	for key, values := range options {
		if (key != "sslmode" && key != "sslrootcert") || len(values) != 1 {
			return nil, ErrUnavailable
		}
	}
	sslmode := options.Get("sslmode")
	if sslmode != "verify-full" && (environment != platformconfig.EnvironmentDevelopment || sslmode != "disable") {
		return nil, ErrUnavailable
	}
	settings, err := pgxpool.ParseConfig(value)
	if err != nil || settings.ConnConfig.User != login || settings.ConnConfig.Database != strings.TrimPrefix(uri.Path, "/") ||
		sslmode == "verify-full" && (settings.ConnConfig.TLSConfig == nil || settings.ConnConfig.TLSConfig.InsecureSkipVerify) {
		return nil, ErrUnavailable
	}
	if len(settings.ConnConfig.RuntimeParams) != 0 {
		return nil, ErrUnavailable
	}
	settings.ConnConfig.ConnectTimeout = 5 * time.Second
	settings.ConnConfig.RuntimeParams = map[string]string{"application_name": authority.Application, "search_path": "pg_catalog"}
	settings.MaxConns, settings.MinConns, settings.MinIdleConns = 4, 0, 0
	settings.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		return initializeRole(ctx, conn, login, authority)
	}
	return settings, nil
}

func initializeRole(ctx context.Context, conn *pgx.Conn, login string, authority DatabaseAuthority) error {
	const query = `SELECT session_user=$1::name AND current_user=$1::name AND EXISTS (
		SELECT 1 FROM pg_roles l JOIN pg_roles g ON g.rolname=$2
		WHERE l.rolname=$1 AND l.rolcanlogin AND NOT g.rolcanlogin
			AND NOT (l.rolinherit OR l.rolsuper OR l.rolcreaterole OR l.rolcreatedb OR l.rolreplication OR l.rolbypassrls
				OR g.rolinherit OR g.rolsuper OR g.rolcreaterole OR g.rolcreatedb OR g.rolreplication OR g.rolbypassrls)
			AND EXISTS (SELECT 1 FROM pg_auth_members m WHERE m.member=l.oid AND m.roleid=g.oid
				AND m.set_option AND NOT m.inherit_option AND NOT m.admin_option)
			AND NOT EXISTS (SELECT 1 FROM pg_auth_members m WHERE m.member=g.oid
				OR (m.member=l.oid AND (m.roleid<>g.oid OR m.inherit_option OR m.admin_option OR NOT m.set_option)))
			AND NOT has_database_privilege(l.oid,current_database(),'CREATE')
			AND NOT has_database_privilege(g.oid,current_database(),'CREATE')
			AND NOT EXISTS (SELECT 1 FROM pg_namespace n WHERE n.nspname !~ '^pg_' AND n.nspname<>'information_schema'
				AND (has_schema_privilege(l.oid,n.oid,'CREATE') OR has_schema_privilege(g.oid,n.oid,'CREATE')))
			AND NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
				WHERE n.nspname !~ '^pg_' AND n.nspname<>'information_schema' AND c.relkind IN ('r','p','v','m','f')
					AND (has_table_privilege(l.oid,c.oid,'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER,MAINTAIN')
						OR has_table_privilege(g.oid,c.oid,'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER,MAINTAIN')
						OR has_any_column_privilege(l.oid,c.oid,'SELECT,INSERT,UPDATE,REFERENCES')
						OR has_any_column_privilege(g.oid,c.oid,'SELECT,INSERT,UPDATE,REFERENCES')))
			AND NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
				WHERE n.nspname !~ '^pg_' AND n.nspname<>'information_schema' AND c.relkind='S'
					AND (has_sequence_privilege(l.oid,c.oid,'USAGE,SELECT,UPDATE') OR has_sequence_privilege(g.oid,c.oid,'USAGE,SELECT,UPDATE')))
			AND NOT EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
				WHERE n.nspname !~ '^pg_' AND n.nspname<>'information_schema' AND p.prorettype<>'trigger'::regtype
					AND ((has_schema_privilege(l.oid,n.oid,'USAGE') AND has_function_privilege(l.oid,p.oid,'EXECUTE'))
						OR (has_schema_privilege(g.oid,n.oid,'USAGE') AND has_function_privilege(g.oid,p.oid,'EXECUTE')
							AND p.oid::regprocedure::text <>$3))))`
	// Reading OIDs from the catalog lets us inspect grants before SET ROLE.
	// Resolving a qualified routine name would require USAGE for the login.
	procedure := strings.ReplaceAll(authority.Procedure, "timestamptz", "timestamp with time zone")
	var exact bool
	if err := conn.QueryRow(ctx, query, login, authority.Role, procedure).Scan(&exact); err != nil || !exact {
		return ErrUnavailable
	}
	if _, err := conn.Exec(ctx, "SET ROLE "+pgx.Identifier{authority.Role}.Sanitize()); err != nil {
		return ErrUnavailable
	}
	return nil
}
