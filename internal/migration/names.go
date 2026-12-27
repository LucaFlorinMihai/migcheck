package migration

import (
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

// ChangedTable returns the table that sql changes rows of if it is an UPDATE,
// DELETE or MERGE, quoted and schema-qualified only if the SQL is. It returns ""
// for other statements.
func ChangedTable(sql string) (string, error) {
	statements, err := split(sql)
	if err != nil || len(statements) != 1 {
		return "", err
	}
	node := statements[0].node
	var relation *pg_query.RangeVar
	switch {
	case node.GetUpdateStmt() != nil:
		relation = node.GetUpdateStmt().Relation
	case node.GetDeleteStmt() != nil:
		relation = node.GetDeleteStmt().Relation
	case node.GetMergeStmt() != nil:
		relation = node.GetMergeStmt().Relation
	default:
		return "", nil
	}
	name := quote(relation.Relname)
	if relation.Schemaname != "" {
		name = quote(relation.Schemaname) + "." + name
	}
	return name, nil
}

func quote(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}
