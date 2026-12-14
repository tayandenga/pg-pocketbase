package migrations

type normalizationIndex struct {
	Name string `db:"name"`
	SQL  string `db:"sql"`
}
