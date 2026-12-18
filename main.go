// prusa-wifi — druk przez Wi-Fi na Prusie MK3S+ wpiętej w USB routera (OpenWrt).
// Udaje przed PrusaSlicerem serwer OctoPrint, trzyma pliki w pamięci routera
// i sam podaje je drukarce (druk przez USB) albo kopiuje na kartę SD drukarki.
package main

import (
	"embed"
	"flag"
	"log"
	"net/http"
	"path/filepath"
	"time"
)

const Wersja = "1.3"

//go:embed www/index.html
var www embed.FS

func main() {
	sciezka := flag.String("konfig", "/etc/prusa-wifi.json", "plik ustawień")
	port := flag.String("port", "", "nadpisuje port drukarki (np. tcp://127.0.0.1:5555)")
	sluchaj := flag.String("sluchaj", "", "nadpisuje adres serwera WWW")
	katalog := flag.String("katalog", "", "nadpisuje katalog plików")
	cisza := flag.Int("cisza", 0, "nadpisuje limit ciszy drukarki [s]")
	flag.Parse()

	cfg, err := wczytajKonfig(*sciezka)
	if err != nil {
		log.Fatalf("ustawienia %s: %v", *sciezka, err)
	}
	if *port != "" {
		cfg.Port = *port
	}
	if *sluchaj != "" {
		cfg.Sluchaj = *sluchaj
	}
	if *katalog != "" {
		cfg.Katalog = *katalog
	}
	if *cisza > 0 {
		cfg.CiszaS = *cisza
	}
	log.SetFlags(0)
	mag, err := nowyMagazyn(cfg.Katalog, cfg.LimitPlikowMB, cfg.MinWolnyRamMB, cfg.PlikKarty)
	if err != nil {
		log.Fatalf("katalog %s: %v", cfg.Katalog, err)
	}
	kopie, err := nowaKopie(filepath.Join(cfg.Katalog, "kopie"), cfg.LimitKopii(), int64(cfg.MinWolnyRamMB)<<20)
	if err != nil {
		log.Fatalf("katalog kopii: %v", err)
	}
	mag.kopie = kopie
	d := nowaDrukarka(cfg, mag)
	d.kopie = kopie
	kopie.Uruchom(d.drukowanaKopia, d.pracujePortem, func(t string) { d.konsola("! " + t) })
	go d.Uruchom()
	go d.Watchdog()
	srv := &http.Server{
		Addr:              cfg.Sluchaj,
		Handler:           nowySerwer(cfg, d, mag).mux,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	log.Printf("prusa-wifi %s: WWW %s, port drukarki %s", Wersja, cfg.Sluchaj, cfg.Port)
	log.Fatal(srv.ListenAndServe())
}
