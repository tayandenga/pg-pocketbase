//go:build !postgres

package search

func geoDistanceExpr(lonA, latA, lonB, latB string) string {
	// Clamp rounding errors at identical and antipodal points.
	return `(6371 * acos(min(1, max(-1, ` +
		`cos(radians(` + latA + `)) * cos(radians(` + latB + `)) * ` +
		`cos(radians(` + lonB + `) - radians(` + lonA + `)) + ` +
		`sin(radians(` + latA + `)) * sin(radians(` + latB + `))` +
		`))))`
}
