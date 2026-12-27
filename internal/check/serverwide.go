package check

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// errServerWide means that the runs of a migration do not start from the same
// server, so they cannot be compared.
var errServerWide = errors.New("the migration changes server-wide objects (roles, tablespaces) " +
	"that the tool cannot undo between runs")

// serverState is what a migration can change outside its database, which
// therefore outlives the copy it ran on: roles, their memberships and settings,
// and tablespaces.
type serverState []serverRow

type serverRow struct {
	roleOID, role string // set for the row of a role
	row           string // the whole row
}

func readServerState(ctx context.Context, conn *pgx.Conn) (serverState, error) {
	rows, err := conn.Query(ctx, `
		SELECT a.oid::text, a.rolname::text, 'role ' || a::text FROM pg_catalog.pg_authid a
		UNION ALL SELECT '', '', 'member ' || m::text FROM pg_catalog.pg_auth_members m
		UNION ALL SELECT '', '', 'tablespace ' || t::text FROM pg_catalog.pg_tablespace t
		UNION ALL SELECT '', '', 'setting ' || s::text FROM pg_catalog.pg_db_role_setting s WHERE s.setdatabase = 0
		ORDER BY 3`)
	if err != nil {
		return nil, fmt.Errorf("read server-wide objects: %w", err)
	}
	state, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (serverRow, error) {
		var r serverRow
		err := row.Scan(&r.roleOID, &r.role, &r.row)
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("read server-wide objects: %w", err)
	}
	return state, nil
}

// restore drops the roles that were created since before was read. It fails with
// errServerWide if the server still differs from before. The databases that the
// roles have privileges or objects in must be gone.
func (before serverState) restore(ctx context.Context, dsn string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("read server-wide objects: %w", err)
	}
	defer conn.Close(ctx)

	after, err := readServerState(ctx, conn)
	if err != nil {
		return err
	}
	var created []string
	for _, r := range after {
		if r.roleOID != "" && !slices.ContainsFunc(before, func(b serverRow) bool { return b.roleOID == r.roleOID }) {
			created = append(created, pgx.Identifier{r.role}.Sanitize())
		}
	}
	var dropErr error
	if len(created) > 0 {
		// One statement, so that memberships between these roles do not matter.
		_, dropErr = conn.Exec(ctx, "DROP ROLE "+strings.Join(created, ", "))
		if after, err = readServerState(ctx, conn); err != nil {
			return err
		}
	}
	switch {
	case slices.Equal(before, after):
		return nil
	case dropErr != nil:
		return fmt.Errorf("%w: %w", errServerWide, dropErr)
	}
	return errServerWide
}
