package migration

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

// TxMode says how a file without its own BEGIN/COMMIT is run.
type TxMode string

const (
	TxSingle TxMode = "single" // the whole file in one transaction
	TxNone   TxMode = "none"   // every statement on its own
)

// Unit is a group of statements that runs together.
type Unit struct {
	Statements []string
	Tx         bool // false: exactly one statement that Postgres refuses inside a transaction
	Alone      bool // one statement outside every transaction of the file; Tx still puts it in one, to read its locks
}

var (
	ErrDownSection  = errors.New("migration has a down section, which would undo the up section; pass a file with only the up statements")
	ErrNoStatements = errors.New("migration has no statements")
)

// downMarker matches the line that starts the down section in goose, dbmate and
// sql-migrate files.
var downMarker = regexp.MustCompile(`(?im)^[ \t]*--[ \t]*(\+goose[ \t]+down|migrate:down|\+migrate[ \t]+down)\b`)

type statement struct {
	sql  string
	node *pg_query.Node
}

// Parse splits sql into units. BEGIN/COMMIT blocks written in the file are kept
// as they are, and every statement outside them runs on its own. A file without
// such blocks is grouped according to mode.
func Parse(sql string, mode TxMode) ([]Unit, error) {
	if downMarker.MatchString(sql) {
		return nil, ErrDownSection
	}
	statements, err := split(sql)
	if err != nil {
		return nil, err
	}

	var units []Unit
	var block []string // statements of the open BEGIN block
	inBlock, hasBlocks := false, false
	for _, s := range statements {
		if t := s.node.GetTransactionStmt(); t != nil {
			switch t.Kind {
			case pg_query.TransactionStmtKind_TRANS_STMT_BEGIN, pg_query.TransactionStmtKind_TRANS_STMT_START:
				inBlock, hasBlocks = true, true // Postgres ignores a repeated BEGIN
				continue
			case pg_query.TransactionStmtKind_TRANS_STMT_COMMIT:
				if !inBlock {
					return nil, errors.New("migration has a COMMIT without a matching BEGIN")
				}
				if len(block) > 0 {
					units = append(units, Unit{Statements: block, Tx: true})
				}
				block, inBlock = nil, t.Chain
				continue
			case pg_query.TransactionStmtKind_TRANS_STMT_ROLLBACK:
				return nil, errors.New("migration contains ROLLBACK, so its changes would not be applied")
			case pg_query.TransactionStmtKind_TRANS_STMT_PREPARE,
				pg_query.TransactionStmtKind_TRANS_STMT_COMMIT_PREPARED,
				pg_query.TransactionStmtKind_TRANS_STMT_ROLLBACK_PREPARED:
				return nil, fmt.Errorf("migration uses two-phase commit, which is not supported: %s", s.sql)
			}
		}
		if inBlock {
			block = append(block, s.sql)
		} else {
			units = append(units, Unit{Statements: []string{s.sql}, Tx: !refusedInTx(s.node), Alone: true})
		}
	}
	if inBlock {
		return nil, errors.New("migration has a BEGIN without a matching COMMIT")
	}
	if len(units) == 0 {
		return nil, ErrNoStatements
	}

	if !hasBlocks && mode == TxSingle {
		all := Unit{Tx: true}
		for _, u := range units {
			all.Statements = append(all.Statements, u.Statements...)
		}
		return []Unit{all}, nil
	}
	return units, nil
}

// RelationNames returns the relations that sql refers to, for the statements that
// Postgres refuses inside a transaction (and their forms without CONCURRENTLY),
// ANALYZE and CLUSTER. Names are schema-qualified only if the SQL is, and are
// quoted where Postgres needs it to read them back unchanged.
func RelationNames(sql string) ([]string, error) {
	statements, err := split(sql)
	if err != nil {
		return nil, err
	}

	var names []string
	add := func(parts ...string) {
		parts = slices.DeleteFunc(parts, func(p string) bool { return p == "" })
		for i, p := range parts {
			parts[i] = quoteIdent(p)
		}
		if len(parts) > 0 {
			names = append(names, strings.Join(parts, "."))
		}
	}
	addRange := func(r *pg_query.RangeVar) {
		if r != nil {
			add(r.Schemaname, r.Relname)
		}
	}

	for _, s := range statements {
		switch n := s.node.Node.(type) {
		case *pg_query.Node_IndexStmt:
			addRange(n.IndexStmt.Relation)
		case *pg_query.Node_DropStmt:
			if n.DropStmt.RemoveType != pg_query.ObjectType_OBJECT_INDEX {
				continue
			}
			for _, object := range n.DropStmt.Objects {
				var parts []string
				for _, item := range object.GetList().GetItems() {
					parts = append(parts, item.GetString_().GetSval())
				}
				add(parts...)
			}
		case *pg_query.Node_ReindexStmt:
			addRange(n.ReindexStmt.Relation) // nil for REINDEX SCHEMA and DATABASE
		case *pg_query.Node_AlterTableStmt:
			for _, cmd := range n.AlterTableStmt.Cmds {
				if detach := detachPartition(cmd); detach != nil {
					addRange(n.AlterTableStmt.Relation)
					addRange(detach.Name)
				}
			}
		case *pg_query.Node_ClusterStmt:
			addRange(n.ClusterStmt.Relation)
		case *pg_query.Node_VacuumStmt:
			for _, rel := range n.VacuumStmt.Rels {
				addRange(rel.GetVacuumRelation().GetRelation())
			}
		}
	}
	return names, nil
}

// split parses sql and returns each statement with its own text.
func split(sql string) ([]statement, error) {
	// The parser stops at a NUL byte and would silently drop the rest.
	if strings.IndexByte(sql, 0) >= 0 {
		return nil, errors.New("migration contains a NUL byte; save it as UTF-8, or as UTF-16 with a byte order mark")
	}
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return nil, fmt.Errorf("parse migration: %w", err)
	}
	statements := make([]statement, 0, len(tree.Stmts))
	for _, raw := range tree.Stmts {
		start := int(raw.StmtLocation) // byte offsets
		end := len(sql)
		if raw.StmtLen > 0 {
			end = start + int(raw.StmtLen)
		}
		statements = append(statements, statement{sql: trimStatement(sql[start:end]), node: raw.Stmt})
	}
	return statements, nil
}

// trimStatement removes surrounding whitespace and leading comments.
func trimStatement(s string) string {
	for {
		s = strings.TrimSpace(s)
		switch {
		case strings.HasPrefix(s, "--"):
			end := strings.IndexAny(s, "\r\n")
			if end < 0 {
				return ""
			}
			s = s[end:]
		case strings.HasPrefix(s, "/*"):
			s = s[blockCommentLen(s):]
		default:
			return s
		}
	}
}

// blockCommentLen returns the length of the block comment at the start of s.
// Block comments nest in Postgres.
func blockCommentLen(s string) int {
	depth := 0
	for i := 0; i+1 < len(s); i++ {
		switch s[i : i+2] {
		case "/*":
			depth++
			i++
		case "*/":
			depth--
			i++
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(s)
}

// refusedInTx reports whether Postgres refuses to run node inside a transaction.
func refusedInTx(node *pg_query.Node) bool {
	switch n := node.Node.(type) {
	case *pg_query.Node_IndexStmt:
		return n.IndexStmt.Concurrent
	case *pg_query.Node_DropStmt:
		return n.DropStmt.Concurrent
	case *pg_query.Node_ClusterStmt:
		return n.ClusterStmt.Relation == nil // every table clustered before
	case *pg_query.Node_ReindexStmt:
		switch n.ReindexStmt.Kind {
		case pg_query.ReindexObjectType_REINDEX_OBJECT_SCHEMA,
			pg_query.ReindexObjectType_REINDEX_OBJECT_DATABASE,
			pg_query.ReindexObjectType_REINDEX_OBJECT_SYSTEM:
			return true
		}
		return enables(n.ReindexStmt.Params, "concurrently")
	case *pg_query.Node_AlterTableStmt:
		return slices.ContainsFunc(n.AlterTableStmt.Cmds, func(cmd *pg_query.Node) bool {
			return detachPartition(cmd).GetConcurrent()
		})
	case *pg_query.Node_VacuumStmt:
		return n.VacuumStmt.IsVacuumcmd // false for ANALYZE
	}
	return false
}

// detachPartition returns the partition of a DETACH PARTITION command, or nil
// for any other ALTER TABLE command.
func detachPartition(cmd *pg_query.Node) *pg_query.PartitionCmd {
	c := cmd.GetAlterTableCmd()
	if c.GetSubtype() != pg_query.AlterTableType_AT_DetachPartition {
		return nil
	}
	return c.GetDef().GetPartitionCmd()
}

// enables reports whether options, as of REINDEX or VACUUM, turn the one with
// this name on. Without a value it is on.
func enables(options []*pg_query.Node, name string) bool {
	return slices.ContainsFunc(options, func(node *pg_query.Node) bool {
		option := node.GetDefElem()
		if option.GetDefname() != name {
			return false
		}
		if option.Arg == nil {
			return true
		}
		if i := option.Arg.GetInteger(); i != nil {
			return i.Ival != 0
		}
		switch strings.ToLower(option.Arg.GetString_().GetSval()) {
		case "false", "off":
			return false
		}
		return true
	})
}

var plainIdent = regexp.MustCompile(`^[a-z_][a-z0-9_$]*$`)

// quoteIdent quotes a parsed identifier if Postgres would otherwise change it.
func quoteIdent(name string) string {
	if plainIdent.MatchString(name) {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
