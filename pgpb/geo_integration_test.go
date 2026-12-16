package pgpb

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/pocketbase/pocketbase/core"
)

func checkGeoDistance(t *testing.T, app core.App) {
	t.Helper()
	c := core.NewBaseCollection("places")
	c.Fields.Add(&core.GeoPointField{Name: "point"}, &core.TextField{Name: "x"})
	if err := app.Save(c); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		`ALTER TABLE places ALTER point DROP NOT NULL`,
		`INSERT INTO places (id, point, x) VALUES
			('near','{"lon":21.1,"lat":52.3}', '2'), ('far','{"lon":-2.5,"lat":40.0}', 'NaN'),
			('same','{"lon":21,"lat":52.2}', '0'), ('empty','{}', 'Infinity'), ('missing', NULL, '-Infinity')`,
	} {
		if _, err := app.DB().NewQuery(sql).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	const distance = "geoDistance(point.lon, point.lat, 21.0, 52.2)"
	check := func(filter, sort string, want ...string) {
		t.Helper()
		rows, err := app.FindRecordsByFilter(c, filter, sort, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, row := range rows {
			ids = append(ids, row.Id)
		}
		if !slices.Equal(ids, want) {
			t.Errorf("%s sorted by %s: got %v, want %v", filter, sort, ids, want)
		}
	}
	check(distance+" < 50", distance+",id", "same", "near")
	check(distance+" != null", "-"+distance, "far", "near", "same")
	check(distance+" = null", "id", "empty", "missing")
	const textDistance = "geoDistance(x, 10, 0, 10)"
	check(textDistance+" < 1", "id", "same")
	check("", textDistance+",id", "same", "near", "empty", "far", "missing")
	for _, expr := range []string{textDistance, "geoDistance(0, x, 0, 10)", "geoDistance(0, 10, x, 10)", "geoDistance(0, 10, 0, x)"} {
		check(expr+" = null", "id", "empty", "far", "missing")
	}
	check("geoDistance(0, 8, 0, 8) = 0 && id = 'near'", "id", "near")
	check("geoDistance(null, 8, 0, 8) = null && id = 'near'", "id", "near")
	for _, p := range []struct {
		id       string
		lon, lat float64
	}{{"near", 21.1, 52.3}, {"far", -2.5, 40}} {
		const rad = math.Pi / 180
		hav := func(x float64) float64 { v := math.Sin(x * rad / 2); return v * v }
		km := 2 * 6371 * math.Asin(math.Sqrt(hav(p.lat-52.2)+math.Cos(p.lat*rad)*math.Cos(52.2*rad)*hav(p.lon-21)))
		check(fmt.Sprintf("%s > %.10f && %s < %.10f", distance, km-1e-7, distance, km+1e-7), "id", p.id)
	}
	for _, invalid := range []string{"geoDistance(0,0,0)", "geoDistance(0,0,0,0)extra", "geoDistance(unknown,0,0,0)"} {
		if _, err := app.FindRecordsByFilter(c, "", invalid, 0, 0); err == nil {
			t.Errorf("accepted invalid sort %q", invalid)
		}
	}
}
