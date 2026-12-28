package migration

import (
	"regexp"
	"slices"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// TableNames returns every name in sql that can be a table: all the relations
// of the parse tree and the objects of DROP TABLE. Names are unquoted,
// schema-qualified only if the SQL is, sorted and without duplicates. It returns
// nil for statements that hide their SQL, such as DO and CALL.
func TableNames(sql string) ([]string, error) {
	statements, err := split(sql)
	if err != nil {
		return nil, err
	}

	var names []string
	for _, s := range statements {
		walk(s.node.ProtoReflect(), func(message protoreflect.ProtoMessage) {
			switch n := message.(type) {
			case *pg_query.RangeVar:
				names = append(names, tableName(n.Schemaname, n.Relname))
			case *pg_query.DropStmt:
				if n.RemoveType != pg_query.ObjectType_OBJECT_TABLE {
					return
				}
				for _, object := range n.Objects {
					var parts []string
					for _, item := range object.GetList().GetItems() {
						parts = append(parts, item.GetString_().GetSval())
					}
					names = append(names, tableName(parts...))
				}
			}
		})
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// tableName joins the last two parts of a name, which are its schema and table.
// Empty parts are left out.
func tableName(parts ...string) string {
	parts = slices.DeleteFunc(parts, func(p string) bool { return p == "" })
	return strings.Join(parts[max(len(parts)-2, 0):], ".")
}

// walk calls visit for message and for every message inside it.
func walk(message protoreflect.Message, visit func(protoreflect.ProtoMessage)) {
	visit(message.Interface())
	message.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		switch {
		case field.Message() == nil: // a scalar; the parse tree has no maps
		case field.IsList():
			for i := range value.List().Len() {
				walk(value.List().Get(i).Message(), visit)
			}
		default:
			walk(value.Message(), visit)
		}
		return true
	})
}

// hiddenChange finds an UPDATE, DELETE or MERGE in the text of a DO block.
var hiddenChange = regexp.MustCompile(
	`(?i)\b(update\s+(only\s+)?("[^"]*"|[^\s;"])+(\s+(as\s+)?\w+)?\s+set|delete\s+from|merge\s+into)\b`)

// DataChanges returns the tables of every UPDATE, DELETE and MERGE in sql,
// wherever in it they are, quoted and schema-qualified only if the SQL is,
// sorted and without duplicates. The SQL of a DO block is text, so hidden only
// says that it seems to have one. A statement that defines a rule or a function
// changes no rows.
func DataChanges(sql string) (tables []string, hidden bool, err error) {
	statements, err := split(sql)
	if err != nil {
		return nil, false, err
	}
	add := func(r *pg_query.RangeVar) {
		name := quote(r.Relname)
		if r.Schemaname != "" {
			name = quote(r.Schemaname) + "." + name
		}
		tables = append(tables, name)
	}
	for _, s := range statements {
		if s.node.GetRuleStmt() != nil || s.node.GetCreateFunctionStmt() != nil {
			continue
		}
		walk(s.node.ProtoReflect(), func(message protoreflect.ProtoMessage) {
			switch n := message.(type) {
			case *pg_query.UpdateStmt:
				add(n.Relation)
			case *pg_query.DeleteStmt:
				add(n.Relation)
			case *pg_query.MergeStmt:
				add(n.Relation)
			case *pg_query.DoStmt:
				for _, arg := range n.Args {
					if def := arg.GetDefElem(); def.GetDefname() == "as" {
						hidden = hidden || hiddenChange.MatchString(def.GetArg().GetString_().GetSval())
					}
				}
			}
		})
	}
	slices.Sort(tables)
	return slices.Compact(tables), hidden, nil
}

// RowWork is what the text of a statement says of how it uses the rows of a
// relation.
type RowWork struct {
	// Query: it reads what it refers to, and does not just define something.
	Query bool
	// Every: it is a CLUSTER, VACUUM or ANALYZE that names no relation, so it may
	// work on any.
	Every bool
	// Rebuilds: it rebuilds what it works on, or its indexes, and lets nobody read
	// that meanwhile.
	Rebuilds bool
}

// RowWorkOf returns the RowWork of sql. SQL that is hidden in a function or a DO
// block does not count.
func RowWorkOf(sql string) (RowWork, error) {
	statements, err := split(sql)
	if err != nil {
		return RowWork{}, err
	}
	var work RowWork
	for _, s := range statements {
		switch n := s.node.Node.(type) {
		case *pg_query.Node_SelectStmt, *pg_query.Node_InsertStmt, *pg_query.Node_UpdateStmt,
			*pg_query.Node_DeleteStmt, *pg_query.Node_MergeStmt:
			work.Query = true
		case *pg_query.Node_CreateTableAsStmt: // also CREATE MATERIALIZED VIEW
			work.Query = !n.CreateTableAsStmt.GetInto().GetSkipData()
		case *pg_query.Node_RefreshMatViewStmt:
			work.Query = !n.RefreshMatViewStmt.SkipData
		case *pg_query.Node_ClusterStmt:
			work.Every = n.ClusterStmt.Relation == nil
			work.Rebuilds = true
		case *pg_query.Node_VacuumStmt:
			work.Every = len(n.VacuumStmt.Rels) == 0
			work.Rebuilds = enables(n.VacuumStmt.Options, "full")
		case *pg_query.Node_ReindexStmt:
			work.Rebuilds = !enables(n.ReindexStmt.Params, "concurrently")
		}
	}
	return work, nil
}

func quote(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}
