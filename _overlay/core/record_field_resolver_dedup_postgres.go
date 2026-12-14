//go:build postgres

package core

import (
	"regexp"
	"strings"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/tools/inflector"
)

// deduplicateJoinedQuery removes the duplicate rows that the joins of the
// resolver may produce.
//
// SQLite accepts SELECT DISTINCT with ORDER BY expressions that are not in
// the select list (a relation field, RANDOM()); PostgreSQL rejects them
// (42P10). When the query sorts by anything other than a plain column of the
// base table, the rows are deduplicated with GROUP BY on the base row
// instead (its primary key, or every column for a view) and each other sort
// expression is reduced to one value per row: the first in the sort
// direction, ignoring NULLs. For a single relation that is its only value;
// for a multiple relation it is the lowest (ASC) or highest (DESC) one.
// SQLite takes the value of an arbitrary joined row in that case (in
// practice the first id stored in the field), so the two differ when the
// stored ids are not in the order of the sorted value. A row
// without any related value sorts as NULL, first ascending and last
// descending, as SQLite orders NULLs (PostgreSQL's default is the reverse).
func deduplicateJoinedQuery(r *RecordFieldResolver, query *dbx.SelectQuery) {
	info := query.Info()
	if len(info.GroupBy) > 0 {
		return // already deduplicated by a previous UpdateQuery
	}

	base := r.baseCollectionAlias
	if base == "" {
		base = inflector.Columnify(r.baseCollection.Name)
	}
	plain := plainBaseColumnSort(base)

	needsGroupBy := false
	for _, expr := range info.OrderBy {
		if !plain.MatchString(expr) {
			needsGroupBy = true
			break
		}
	}
	if !needsGroupBy {
		query.Distinct(true)
		return
	}

	if r.baseCollection.IsView() {
		cols := make([]string, 0, len(r.baseCollection.Fields))
		for _, f := range r.baseCollection.Fields {
			cols = append(cols, "[["+base+"."+f.GetName()+"]]")
		}
		query.GroupBy(cols...)
	} else {
		query.GroupBy("[[" + base + ".id]]")
	}

	orderBy := make([]string, 0, len(info.OrderBy))
	for _, expr := range info.OrderBy {
		orderBy = append(orderBy, groupedSortExpr(expr, plain))
	}
	query.OrderBy(orderBy...)
}

// plainBaseColumnSort matches "[[base.col]] DIR" and "[[base]].[[col]] DIR",
// or a comma-separated list of them (the @rowid sort is "created, id").
func plainBaseColumnSort(base string) *regexp.Regexp {
	b := regexp.QuoteMeta(base)
	col := `(\[\[` + b + `\.\w+\]\]|\[\[` + b + `\]\]\.\[\[\w+\]\])( (?i:ASC|DESC))?`
	return regexp.MustCompile(`^` + col + `(, ` + col + `)*$`)
}

// groupedSortExpr reduces a sort expression to one value per group.
func groupedSortExpr(expr string, plain *regexp.Regexp) string {
	if plain.MatchString(expr) || strings.EqualFold(expr, "RANDOM()") {
		return expr
	}

	value, dir := expr, "ASC"
	if i := strings.LastIndexByte(expr, ' '); i > 0 {
		switch suffix := strings.ToUpper(expr[i+1:]); suffix {
		case "ASC", "DESC":
			value, dir = expr[:i], suffix
		}
	}

	nulls := " NULLS FIRST"
	if dir == "DESC" {
		nulls = " NULLS LAST"
	}

	return "(array_agg(" + value + " ORDER BY " + value + " " + dir + " NULLS LAST))[1] " + dir + nulls
}
