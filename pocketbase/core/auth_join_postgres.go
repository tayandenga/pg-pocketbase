//go:build postgres

package core

import (
	"fmt"

	"github.com/pocketbase/dbx"
)

// authIdJoinExpr returns the ON expression that joins the auth collection
// alias to the current request auth id.
//
// The auth id parameter is cast to text (see paramCastExpr) because pgx may
// bind it with a type PostgreSQL cannot compare with the text id column.
func authIdJoinExpr(alias string, placeholder string, authId string) dbx.Expression {
	return dbx.NewExp(
		fmt.Sprintf("[[%s.id]] = %s", alias, paramCastExpr(placeholder)),
		dbx.Params{placeholder: authId},
	)
}
