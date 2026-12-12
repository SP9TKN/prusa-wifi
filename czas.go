package main

import "time"

// czasPL — czas polski (CET/CEST) bez bazy stref czasowych: Go na routerze (OpenWrt, brak /etc/localtime) zna tylko
// UTC, a godziny w konsoli mają być takie jak na zegarku. Czas letni UE: od ostatniej niedzieli marca 01:00 UTC
// do ostatniej niedzieli października 01:00 UTC.
func czasPL(t time.Time) time.Time {
	u := t.UTC()
	if latoUE(u) {
		return u.In(strefaLato)
	}
	return u.In(strefaZima)
}

var (
	strefaZima = time.FixedZone("CET", 3600)
	strefaLato = time.FixedZone("CEST", 2*3600)
)

// ostatniaNiedziela — ostatnia niedziela miesiąca, 01:00 UTC (wtedy w UE zmienia się czas).
func ostatniaNiedziela(rok int, m time.Month) time.Time {
	d := time.Date(rok, m+1, 1, 1, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	return d.AddDate(0, 0, -int(d.Weekday()))
}

func latoUE(u time.Time) bool {
	return !u.Before(ostatniaNiedziela(u.Year(), time.March)) && u.Before(ostatniaNiedziela(u.Year(), time.October))
}
