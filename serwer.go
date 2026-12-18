package main

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type Serwer struct {
	cfg *Konfig
	d   *Drukarka
	mag *Magazyn
	mux *http.ServeMux
}

func nowySerwer(cfg *Konfig, d *Drukarka, mag *Magazyn) *Serwer {
	s := &Serwer{cfg: cfg, d: d, mag: mag, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /{$}", s.strona)
	// Zgodność z OctoPrint (PrusaSlicer: typ hosta „OctoPrint”).
	s.mux.HandleFunc("GET /api/version", s.wersja)
	s.mux.HandleFunc("GET /api/server", s.serwerInfo)
	s.mux.HandleFunc("POST /api/files/local", s.wgraj)
	s.mux.HandleFunc("POST /api/files/sdcard", s.wgrajSD)
	s.mux.HandleFunc("GET /api/job", s.job)
	// Własne API (strona WWW i inne programy, np. panel na wyświetlaczu).
	s.mux.HandleFunc("GET /api/stan", s.stan)
	s.mux.HandleFunc("POST /api/akcja", s.akcja)
	s.mux.HandleFunc("POST /api/gcode", s.gcode)
	s.mux.HandleFunc("POST /api/ustawienia", s.ustawienia)
	s.mux.HandleFunc("GET /api/watki", s.watki)
	s.mux.HandleFunc("GET /api/historia", s.historia)
	s.mux.HandleFunc("GET /api/kopia", s.kopia) // 1.3: treść pliku z karty (do podglądu G-code)
	return s
}

// watki — zrzut stosów wszystkich gorutyn (diagnostyka zawieszeń).
func (s *Serwer) watki(w http.ResponseWriter, r *http.Request) {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(buf[:n])
}

func piszJSON(w http.ResponseWriter, kod int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(kod)
	json.NewEncoder(w).Encode(v)
}

func blad(w http.ResponseWriter, kod int, tresc string) {
	piszJSON(w, kod, map[string]any{"error": tresc, "blad": tresc})
}

func (s *Serwer) kluczOK(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.KluczAPI == "" {
		return true
	}
	k := r.Header.Get("X-Api-Key")
	if k == "" {
		k = r.URL.Query().Get("apikey")
	}
	if k != s.cfg.KluczAPI {
		blad(w, http.StatusForbidden, "zły klucz API")
		return false
	}
	return true
}

func (s *Serwer) strona(w http.ResponseWriter, r *http.Request) {
	b, err := www.ReadFile("www/index.html")
	if err != nil {
		http.Error(w, "brak strony", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(b)
}

func (s *Serwer) wersja(w http.ResponseWriter, r *http.Request) {
	if !s.kluczOK(w, r) {
		return
	}
	piszJSON(w, 200, map[string]any{"api": "0.1", "server": "1.10.0", "text": "OctoPrint 1.10.0 (prusa-wifi " + Wersja + ")"})
}

func (s *Serwer) serwerInfo(w http.ResponseWriter, r *http.Request) {
	if !s.kluczOK(w, r) {
		return
	}
	piszJSON(w, 200, map[string]any{"version": "1.10.0", "safemode": nil})
}

func (s *Serwer) wgrajSD(w http.ResponseWriter, r *http.Request) { s.przyjmij(w, r, "sd") }
func (s *Serwer) wgraj(w http.ResponseWriter, r *http.Request)   { s.przyjmij(w, r, "") }

// przyjmij — wgranie pliku (PrusaSlicer albo strona). Pola: file, print/select (true/false),
// opcjonalnie cel: "router" | "usb" | "sd" | "sd-druk".
func (s *Serwer) przyjmij(w http.ResponseWriter, r *http.Request, domyslnyCel string) {
	if !s.kluczOK(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 400<<20)
	mr, err := r.MultipartReader()
	if err != nil {
		blad(w, 400, "oczekiwano formularza multipart: "+err.Error())
		return
	}
	drukuj := false
	cel := ""
	var meta *MetaPliku
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			blad(w, 400, "błąd formularza: "+err.Error())
			return
		}
		switch part.FormName() {
		case "print", "select":
			v, _ := io.ReadAll(io.LimitReader(part, 16))
			if part.FormName() == "print" && strings.EqualFold(strings.TrimSpace(string(v)), "true") {
				drukuj = true
			}
		case "cel":
			v, _ := io.ReadAll(io.LimitReader(part, 16))
			cel = strings.TrimSpace(string(v))
		case "file":
			if meta != nil {
				break
			}
			mp, err := s.mag.Zapisz(part.FileName(), part, r.ContentLength)
			if err != nil {
				log.Printf("wgrywanie %q: %v", part.FileName(), err)
				blad(w, 409, err.Error())
				return
			}
			meta = &mp
			log.Printf("wgrano %s (%d B, w pamięci %d B, %d linii)", mp.Nazwa, mp.Rozmiar, mp.Gz, mp.Linie)
			s.d.konsola("! Wgrano plik " + mp.Nazwa)
		}
		part.Close()
	}
	if meta == nil {
		blad(w, 400, "brak pliku w formularzu")
		return
	}
	if cel == "" {
		switch {
		case domyslnyCel == "sd" && drukuj:
			cel = "sd-druk"
		case domyslnyCel == "sd":
			cel = "sd"
		case drukuj && s.cfg.TrybDrukuj() == "sd":
			cel = "sd-druk"
		case drukuj:
			cel = "usb"
		default:
			cel = "router"
		}
	}
	var werr error
	switch cel {
	case "usb":
		werr = s.d.Wyslij("drukuj", meta.Nazwa)
	case "sd":
		werr = s.d.Wyslij("na-karte", meta.Nazwa)
	case "sd-druk":
		werr = s.d.Wyslij("na-karte-drukuj", meta.Nazwa)
	}
	if werr != nil {
		blad(w, 409, "Plik zapisany w routerze, ale nie uruchomiono: "+werr.Error())
		return
	}
	piszJSON(w, 201, map[string]any{
		"done": true,
		"files": map[string]any{"local": map[string]any{"name": meta.Nazwa, "origin": "local",
			"refs": map[string]any{"resource": "/api/files/local/" + meta.Nazwa}}},
		"plik": meta, "cel": cel,
	})
}

func (s *Serwer) job(w http.ResponseWriter, r *http.Request) {
	if !s.kluczOK(w, r) {
		return
	}
	st, _ := s.d.Migawka()
	stan := "Offline"
	switch st.Polaczenie {
	case PolGotowa:
		stan = "Operational"
	case PolCzeka:
		stan = "Connecting"
	}
	var plik any
	var postep any = map[string]any{"completion": nil, "printTime": nil, "printTimeLeft": nil}
	if st.Druk != nil && (st.Druk.Stan == DrukDrukuje || st.Druk.Stan == DrukPauza || st.Druk.Stan == DrukAnulowanie) {
		stan = map[string]string{DrukDrukuje: "Printing", DrukPauza: "Paused", DrukAnulowanie: "Cancelling"}[st.Druk.Stan]
		plik = map[string]any{"name": st.Druk.Plik, "origin": map[string]string{"usb": "local", "sd": "sdcard"}[st.Druk.Zrodlo]}
		var left any
		if st.Druk.PozostaloMin >= 0 {
			left = st.Druk.PozostaloMin * 60
		}
		postep = map[string]any{"completion": st.Druk.Procent, "printTime": st.Druk.CzasS, "printTimeLeft": left}
	}
	piszJSON(w, 200, map[string]any{"job": map[string]any{"file": plik}, "progress": postep, "state": stan})
}

// historia — temperatury do wykresów: próbki nowsze niż ?od= (unix s), ostatnie 24 h.
func (s *Serwer) historia(w http.ResponseWriter, r *http.Request) {
	od, _ := strconv.ParseInt(r.URL.Query().Get("od"), 10, 64)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(s.d.hist.JSON(od))
}

func (s *Serwer) stan(w http.ResponseWriter, r *http.Request) {
	st, kons := s.d.Migawka()
	for i := range st.SDPliki { // Migawka dała własną kopię listy
		st.SDPliki[i].Kopia = s.d.kopie.Jest(st.SDPliki[i].Nazwa, st.SDPliki[i].Rozmiar)
	}
	kopieGz, kopieIle := s.d.kopie.Razem()
	odp := map[string]any{
		"stan":  st,
		"pliki": s.mag.Lista(),
		"pamiec": map[string]any{
			"wolny_ram":   wolnyRAM(),
			"pliki_gz":    s.mag.RazemGz(),
			"limit":       int64(s.cfg.LimitPlikowMB) << 20,
			"kopie_gz":    kopieGz,
			"kopie_limit": s.d.kopie.Limit(),
			"kopie_ile":   kopieIle,
		},
	}
	if r.URL.Query().Get("konsola") != "0" {
		odp["konsola"] = kons
	}
	piszJSON(w, 200, odp)
}

// kopia — GET /api/kopia?nazwa=NAZWA.GCO: kopia pliku z karty, bajt w bajt jak na karcie. Klient, który przyjmuje
// gzip, dostaje plik tak, jak leży w routerze; reszta — rozpakowany w locie, kawałkami (bez wczytywania do RAM).
func (s *Serwer) kopia(w http.ResponseWriter, r *http.Request) {
	f, m, err := s.d.kopie.Otworz(r.URL.Query().Get("nazwa"))
	if err != nil {
		piszJSON(w, http.StatusNotFound, map[string]any{"blad": "brak kopii"})
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Vary", "Accept-Encoding")
	h.Set("X-Kopia-Rozmiar", strconv.FormatInt(m.Rozmiar, 10))
	h.Set("X-Kopia-Kiedy", strconv.FormatInt(m.Kiedy, 10))
	if przyjmujeGzip(r.Header.Get("Accept-Encoding")) {
		h.Set("Content-Encoding", "gzip")
		h.Set("Content-Length", strconv.FormatInt(m.Gz, 10))
		if r.Method != http.MethodHead {
			io.Copy(w, f)
		}
		return
	}
	gr, err := gzip.NewReader(f)
	if err != nil {
		blad(w, 500, "uszkodzona kopia")
		return
	}
	defer gr.Close()
	h.Set("Content-Length", strconv.FormatInt(m.Rozmiar, 10))
	if r.Method == http.MethodHead {
		return
	}
	buf := make([]byte, 32<<10)
	for {
		n, rerr := gr.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
			if s.d.pracujePortem() {
				time.Sleep(5 * time.Millisecond) // zapis na kartę i druk przez USB mają pierwszeństwo
			}
		}
		if rerr != nil {
			return
		}
	}
}

// przyjmujeGzip — nagłówek Accept-Encoding zawiera gzip (i nie z q=0).
func przyjmujeGzip(ae string) bool {
	for _, c := range strings.Split(ae, ",") {
		f := strings.Split(c, ";")
		if !strings.EqualFold(strings.TrimSpace(f[0]), "gzip") {
			continue
		}
		for _, p := range f[1:] {
			if v, ok := strings.CutPrefix(strings.TrimSpace(p), "q="); ok {
				if q, err := strconv.ParseFloat(v, 64); err == nil && q == 0 {
					return false
				}
			}
		}
		return true
	}
	return false
}

type zadanieAkcji struct {
	Akcja string `json:"akcja"`
	Plik  string `json:"plik"`
	Cel   string `json:"cel"`
}

func (s *Serwer) akcja(w http.ResponseWriter, r *http.Request) {
	var a zadanieAkcji
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&a); err != nil {
		blad(w, 400, "zły JSON")
		return
	}
	var err error
	switch a.Akcja {
	case "polacz", "rozlacz", "pauza", "wznow", "anuluj", "sd-lista":
		err = s.d.Wyslij(a.Akcja, "")
	case "drukuj":
		switch a.Cel {
		case "sd":
			err = s.d.Wyslij("na-karte-drukuj", a.Plik)
		default:
			err = s.d.Wyslij("drukuj", a.Plik)
		}
	case "na-karte":
		err = s.d.Wyslij("na-karte", a.Plik)
	case "sd-drukuj", "sd-usun":
		if a.Plik == "" || strings.ContainsAny(a.Plik, " \t\r\n;") {
			blad(w, 400, "zła nazwa pliku na karcie")
			return
		}
		err = s.d.Wyslij(a.Akcja, a.Plik)
	case "usun":
		err = s.mag.Usun(a.Plik)
	case "reset-wylacz":
		// Układ USB drukarki (ATmega32U2) przestaje resetować drukarkę przy otwarciu portu.
		if err = s.d.Wyslij("surowa", ";C32u2_RMD"); err == nil {
			err = s.cfg.Ustaw(func(k *Konfig) { k.AutoLaczenie = true })
		}
	case "reset-wlacz":
		// Przywraca fabryczne zachowanie (potrzebne przed aktualizacją firmware przez USB).
		if err = s.d.Wyslij("surowa", ";C32u2_RME"); err == nil {
			err = s.cfg.Ustaw(func(k *Konfig) { k.AutoLaczenie = false })
		}
	default:
		blad(w, 400, "nieznana akcja")
		return
	}
	if err != nil {
		blad(w, 409, err.Error())
		return
	}
	piszJSON(w, 200, map[string]any{"ok": true})
}

func (s *Serwer) gcode(w http.ResponseWriter, r *http.Request) {
	var g struct {
		Gcode string `json:"gcode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&g); err != nil {
		blad(w, 400, "zły JSON")
		return
	}
	if err := s.d.Wyslij("gcode", g.Gcode); err != nil {
		blad(w, 409, err.Error())
		return
	}
	piszJSON(w, 200, map[string]any{"ok": true})
}

func (s *Serwer) ustawienia(w http.ResponseWriter, r *http.Request) {
	var u struct {
		AutoLaczenie *bool   `json:"auto_laczenie"`
		DrukujZ      *string `json:"drukuj_z"`
		SzybkiZapis  *bool   `json:"szybki_zapis"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&u); err != nil {
		blad(w, 400, "zły JSON")
		return
	}
	err := s.cfg.Ustaw(func(k *Konfig) {
		if u.AutoLaczenie != nil {
			k.AutoLaczenie = *u.AutoLaczenie
		}
		if u.DrukujZ != nil && (*u.DrukujZ == "usb" || *u.DrukujZ == "sd") {
			k.DrukujZ = *u.DrukujZ
		}
		if u.SzybkiZapis != nil {
			k.SzybkiZapis = *u.SzybkiZapis
		}
	})
	if err != nil {
		blad(w, 500, err.Error())
		return
	}
	piszJSON(w, 200, map[string]any{"ok": true})
}
