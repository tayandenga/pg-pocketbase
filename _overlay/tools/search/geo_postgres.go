//go:build postgres

package search

import "strings"

func geoDistanceExpr(lonA, latA, lonB, latB string) string {
	coord := func(value string) string {
		if strings.HasSuffix(value, "::jsonb") {
			return "(" + value + " #>> '{}')"
		}
		return "(" + value + ")::text"
	}
	return "pgpb_geo_distance(" + coord(lonA) + ", " + coord(latA) + ", " + coord(lonB) + ", " + coord(latB) + ")"
}
