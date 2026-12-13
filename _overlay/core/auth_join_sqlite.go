//go:build !postgres

package core

import "github.com/pocketbase/dbx"

// authIdJoinExpr returns the ON expression that joins the auth collection
// alias to the current request auth id (upstream behavior).
func authIdJoinExpr(alias string, _ string, authId string) dbx.Expression {
	return dbx.HashExp{(alias + ".id"): authId}
}
