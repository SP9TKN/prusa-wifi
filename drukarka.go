package main

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Stany połączenia.
const (
	PolBrak       = "brak"       // drukarka nie jest wpięta w USB routera
	PolRozlaczona = "rozlaczona" // wpięta, port zamknięty
	PolCzeka      = "czeka"      // port otwarty, drukarka nie odpowiada (wyłączona albo startuje)
	PolGotowa     = "gotowa"
)

// Stany wydruku.
const (
	DrukDrukuje    = "drukuje"
	DrukPauza      = "pauza"
	DrukAnulowanie = "anulowanie"
	DrukKoniec     = "zakonczony"
	DrukAnulowany  = "anulowany"
	DrukBlad       = "blad"
)

type StanDruku struct {
	Zrodlo        string  `json:"zrodlo"` // "usb" (z routera) albo "sd" (z karty drukarki)
	Plik          string  `json:"plik"`
	Stan          string  `json:"stan"`
	Procent       float64 `json:"procent"`
	PozostaloMin  int     `json:"pozostalo_min"` // -1 = nieznane
	Start         int64   `json:"start"`
	CzasS         int64   `json:"czas_s"`
	Linie         int     `json:"linie"`
	LinieRazem    int64   `json:"linie_razem"`
	PauzaDrukarki bool    `json:"pauza_drukarki"` // drukarka sama wstrzymała (np. zmiana filamentu)
	Ponowienia    int     `json:"ponowienia"`
	Komunikat     string  `json:"komunikat"`
	// 1.3, do podglądu G-code: nazwa 8.3 (z karty; przy druku przez USB klucz kopii, jeśli jest) i pozycja w pliku
	// (z karty: M27 „SD printing byte X/Y”; przez USB: wysłane bajty w postaci pliku na karcie). Brak = nieznane.
	SDNazwa string `json:"sd_nazwa,omitempty"`
	Bajt    *int64 `json:"bajt,omitempty"`
	Bajty   *int64 `json:"bajty,omitempty"`
}

type StanZapisu struct {
	Plik       string  `json:"plik"`
	SDNazwa    string  `json:"sd_nazwa"`
	Stan       string  `json:"stan"` // "zapis" | "gotowe" | "blad" | "przerwany"
	Linie      int     `json:"linie"`
	LinieRazem int64   `json:"linie_razem"`
	Procent    float64 `json:"procent"`
	Start      int64   `json:"start"`
	CzasS      int64   `json:"czas_s"`
	PozostaloS int64   `json:"pozostalo_s"`
	LiniiNaS   float64 `json:"linii_na_s"`
	KBNaS      float64 `json:"kb_na_s"`
	DrukujPo   bool    `json:"drukuj_po"`
	Szybki     bool    `json:"szybki"`     // kilka linii naraz (false: po jednej linii — wyłączone w ustawieniach albo po błędzie transmisji)
	Ponowienia int     `json:"ponowienia"` // błędy transmisji w tym zapisie
	Komunikat  string  `json:"komunikat"`
}

type PlikSD struct {
	Nazwa   string `json:"nazwa"`
	Rozmiar int64  `json:"rozmiar"`
	Opis    string `json:"opis,omitempty"`     // nazwa oryginalna, jeśli plik wgrał ten program
	Kiedy   int64  `json:"kiedy,omitempty"`    // kiedy ten program skopiował go na kartę (unix s)
	Dluga   string `json:"dluga,omitempty"`    // długa nazwa z karty (M20 L), gdy inna niż 8.3
	DataFat string `json:"data_fat,omitempty"` // data pliku na karcie (M20 T, czas lokalny „RRRR-MM-DD GG:MM”), gdy wiarygodna
	Kopia   bool   `json:"kopia"`              // 1.3: router ma kopię tego pliku (ta sama długość) — GET /api/kopia
}

type Temperatury struct {
	Dysza    float64 `json:"dysza"`
	DyszaCel float64 `json:"dysza_cel"`
	Stol     float64 `json:"stol"`
	StolCel  float64 `json:"stol_cel"`
}

type Stan struct {
	Wersja       string      `json:"wersja"`
	Port         string      `json:"port"`
	Obecna       bool        `json:"obecna"`
	Polaczenie   string      `json:"polaczenie"`
	Firmware     string      `json:"firmware"`
	Model        string      `json:"model"`
	Temp         Temperatury `json:"temp"`
	TempCzas     int64       `json:"temp_czas"`
	Zajeta       string      `json:"zajeta"`
	ZajetaCzas   int64       `json:"zajeta_czas"`
	SDDrukuje    bool        `json:"sd_drukuje"`
	SDKarta      bool        `json:"sd_karta"`
	SDPliki      []PlikSD    `json:"sd_pliki"`
	Druk         *StanDruku  `json:"druk"`
	Zapis        *StanZapisu `json:"zapis"`
	Oczekuje     string      `json:"oczekuje"`
	Komunikat    string      `json:"komunikat"`
	KomCzas      int64       `json:"kom_czas"`
	Ponowienia   int         `json:"ponowienia"`
	AutoLaczenie bool        `json:"auto_laczenie"`
	DrukujZ      string      `json:"drukuj_z"`
	SzybkiZapis  bool        `json:"szybki_zapis"`
	Teraz        int64       `json:"teraz"`
}

type komenda struct {
	rodzaj string
	arg    string
	odp    chan error
}

type Drukarka struct {
	cfg   *Konfig
	mag   *Magazyn
	kopie *Kopie
	kom   chan komenda

	mu   sync.Mutex
	st   Stan
	kons []string

	tetno atomic.Int64 // ostatni obieg pętli sesji (unix nano); 0 = poza sesją

	hist HistoriaTemp // temperatury do wykresów (ostatnie 24 h)
}

// Watchdog — gdy pętla sesji stoi dłużej niż 30 s, zapisuje do dziennika zrzut wszystkich gorutyn.
func (d *Drukarka) Watchdog() {
	zgloszone := false
	for range time.Tick(5 * time.Second) {
		t := d.tetno.Load()
		if t == 0 || time.Since(time.Unix(0, t)) < 30*time.Second {
			zgloszone = false
			continue
		}
		if !zgloszone {
			zgloszone = true
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			log.Printf("WATCHDOG: pętla drukarki stoi od %s\n%s", time.Since(time.Unix(0, t)).Round(time.Second), buf[:n])
		}
	}
}

func nowaDrukarka(cfg *Konfig, mag *Magazyn) *Drukarka {
	return &Drukarka{cfg: cfg, mag: mag, kom: make(chan komenda), st: Stan{Wersja: Wersja, Polaczenie: PolBrak}}
}

func (d *Drukarka) zm(f func(s *Stan)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f(&d.st)
}

func (d *Drukarka) komunikat(t string) {
	log.Print(t)
	d.zm(func(s *Stan) { s.Komunikat = t; s.KomCzas = time.Now().Unix() })
	d.konsola("! " + t)
}

func (d *Drukarka) konsola(l string) {
	if len(l) > 200 {
		l = l[:200] + "…"
	}
	l = czasPL(time.Now()).Format("15:04:05 ") + l
	d.mu.Lock()
	d.kons = append(d.kons, l)
	if len(d.kons) > 150 {
		d.kons = append(d.kons[:0], d.kons[len(d.kons)-120:]...)
	}
	d.mu.Unlock()
}

func drukAktywny(d *StanDruku) bool {
	return d != nil && (d.Stan == DrukDrukuje || d.Stan == DrukPauza || d.Stan == DrukAnulowanie)
}

// drukowanaKopia — nazwa 8.3 pliku, który się drukuje (jego kopii nie wolno usunąć).
func (d *Drukarka) drukowanaKopia() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if drukAktywny(d.st.Druk) {
		return d.st.Druk.SDNazwa
	}
	return ""
}

// pracujePortem — trwa zapis na kartę albo druk przez USB: praca w tle (kopie) ustępuje.
func (d *Drukarka) pracujePortem() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return (d.st.Zapis != nil && d.st.Zapis.Stan == "zapis") || (drukAktywny(d.st.Druk) && d.st.Druk.Zrodlo == "usb")
}

// Migawka — kopia stanu do JSON.
func (d *Drukarka) Migawka() (Stan, []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.st
	if s.Druk != nil {
		k := *s.Druk
		s.Druk = &k
	}
	if s.Zapis != nil {
		k := *s.Zapis
		s.Zapis = &k
	}
	s.SDPliki = append([]PlikSD(nil), s.SDPliki...)
	s.AutoLaczenie = d.cfg.Auto()
	s.SzybkiZapis = d.cfg.Szybki()
	s.DrukujZ = d.cfg.TrybDrukuj()
	s.Teraz = time.Now().Unix()
	return s, append([]string(nil), d.kons...)
}

// Wyslij przekazuje polecenie do pętli drukarki i czeka na wynik.
func (d *Drukarka) Wyslij(rodzaj, arg string) error {
	k := komenda{rodzaj: rodzaj, arg: arg, odp: make(chan error, 1)}
	select {
	case d.kom <- k:
	case <-time.After(10 * time.Second):
		return errors.New("program drukarki nie odpowiada")
	}
	select {
	case err := <-k.odp:
		return err
	case <-time.After(10 * time.Second):
		return errors.New("brak odpowiedzi")
	}
}

func (d *Drukarka) znajdz() (string, string) {
	p := d.cfg.Port
	switch {
	case strings.HasPrefix(p, "tcp://"):
		return p, ""
	case p == "" || p == "auto":
		return znajdzACM()
	default:
		if _, err := os.Stat(p); err == nil {
			return p, znacznikDla(p)
		}
		return "", ""
	}
}

func (d *Drukarka) plikZnacznika() string { return filepath.Join(d.cfg.Katalog, "polaczono") }

// moznaAutomatycznie — czy wolno otworzyć port bez pytania.
// Otwarcie portu po świeżym podłączeniu USB resetuje drukarkę (chyba że wyłączono to ;C32u2_RMD),
// więc same łączymy się tylko, gdy reset jest wyłączony albo gdy ten sam port był już przez nas
// otwarty od ostatniego podłączenia (np. restart samego programu — DTR już jest ustawiony).
func (d *Drukarka) moznaAutomatycznie(znacznik string) bool {
	if d.cfg.Auto() {
		return true
	}
	if znacznik == "" {
		return false
	}
	b, err := os.ReadFile(d.plikZnacznika())
	return err == nil && strings.TrimSpace(string(b)) == znacznik
}

const (
	koniecZerwanie = iota
	koniecReczny
	koniecBladOtwarcia
)

// Uruchom — główna pętla: pilnuje obecności drukarki i prowadzi sesje.
func (d *Drukarka) Uruchom() {
	reczneRozlaczenie := false
	chce := false
	var oczekujace *zlecenie
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		port, znacznik := d.znajdz()
		ob := port != ""
		d.zm(func(s *Stan) {
			s.Obecna = ob
			s.Port = port
			s.Polaczenie = PolBrak
			if ob {
				s.Polaczenie = PolRozlaczona
			}
			if oczekujace != nil {
				s.Oczekuje = oczekujace.nazwa
			} else {
				s.Oczekuje = ""
			}
		})
		if !ob {
			reczneRozlaczenie = false
		}
		if ob && (chce || (!reczneRozlaczenie && d.moznaAutomatycznie(znacznik))) {
			chce = false
			powod := d.sesja(port, znacznik, oczekujace)
			oczekujace = nil
			switch powod {
			case koniecReczny, koniecBladOtwarcia:
				reczneRozlaczenie = true
			}
			if powod == koniecBladOtwarcia {
				time.Sleep(2 * time.Second)
			}
			continue
		}
		select {
		case k := <-d.kom:
			switch k.rodzaj {
			case "polacz":
				if !ob {
					k.odp <- errors.New("drukarka nie jest podłączona do routera (USB)")
				} else {
					chce = true
					k.odp <- nil
				}
			case "drukuj", "na-karte", "na-karte-drukuj":
				if !ob {
					k.odp <- errors.New("drukarka nie jest podłączona do routera (USB)")
				} else {
					chce = true
					oczekujace = &zlecenie{nazwa: k.arg, tryb: k.rodzaj}
					k.odp <- nil
				}
			case "rozlacz":
				reczneRozlaczenie = true
				k.odp <- nil
			default:
				k.odp <- errors.New("drukarka nie jest połączona — kliknij „Połącz”")
			}
		case <-tick.C:
		}
	}
}

func (d *Drukarka) zapiszZnacznik(znacznik string) {
	if znacznik != "" {
		os.WriteFile(d.plikZnacznika(), []byte(znacznik+"\n"), 0644)
	}
}
