package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const historiaMax = 300

type zlecenie struct {
	nazwa string
	tryb  string // "drukuj" (USB) | "na-karte" | "na-karte-drukuj"
	wolno bool   // zapis na kartę bez wysyłania z wyprzedzeniem (powtórka po błędzie)
	proba int    // która to próba zapisu tego pliku (0 = pierwsza)
}

// Szybki zapis na kartę (1.2): linie pliku idą z wyprzedzeniem, ale niepotwierdzonych bajtów jest najwyżej tyle, ile
// mieści bufor odbiorczy drukarki z zapasem (Prusa-Firmware 3.14.1: RX_BUFFER_SIZE 128, czyli 127 B, a przy 127 B
// get_command czyści bufor bez prośby o powtórzenie — „Full RX Buffer”). Każde „ok” przy zapisie na kartę zwalnia
// jedną linię (najstarszą). Po błędzie (Resend) drukarka czyści bufor, więc linie za błędną przepadają albo są
// odrzucane — czekamy, aż wszystko ucichnie (drenaż), i resztę pliku wysyłamy po jednej linii.
const oknoBajtow = 120

type lotLinii struct{ nr, dl int }

// drenaz — po błędzie w szybkim zapisie: zbieramy odpowiedzi na linie, które były w drodze.
type drenaz struct {
	n        int // od tej linii drukarka chce dalej (Resend)
	przyjete int // linie z lotu przed n: każda da jeszcze swoje „ok”
	ok, rs   int // od początku drenażu: „ok” i „Resend” (każdy Resend ma swoje „ok”)
	cisza    time.Time
}

type trybZadania int

const (
	trybUSB     trybZadania = iota // druk z routera, linia po linii przez USB
	trybZapisSD                    // kopiowanie pliku na kartę SD drukarki (M28/M29)
)

type zadanie struct {
	tryb        trybZadania
	nazwa       string
	meta        MetaPliku
	cz          *Czytnik
	start       time.Time
	koniecPliku bool
	linie       int
	bajty       int64

	// druk USB
	pauzaHosta     bool // my wstrzymaliśmy (M601)
	pauzaDrukarki  bool // drukarka zgłosiła //action:paused (np. zmiana filamentu)
	anulowanie     bool
	czasAnulowania time.Time
	m73P, m73R     int

	// zapis na kartę
	sdNazwa      string
	drukujPo     bool
	trybZlecenia string // "na-karte" | "na-karte-drukuj" (do powtórki)
	m28Wyslane   bool
	m28Ok        bool
	m29Wyslane   bool
	przerwij     bool
	szybko       bool // linie z wyprzedzeniem (do pierwszego błędu)
	szybkiStart  bool
	ponowienia   int
	uszkodzony   bool // drukarka przyjęła coś spoza pliku (resztkę linii po błędzie) — plik na karcie do powtórki
	proba        int
	sprawdzanie  bool // po M29: czekamy na listę karty, żeby porównać rozmiar pliku
	sprawdzOd    time.Time
}

// sdDruk — śledzenie druku z karty SD (nasz albo uruchomiony na panelu drukarki).
type sdDruk struct {
	nazwa      string
	opis       string
	start      time.Time
	pauza      bool
	procent    float64
	widziany   bool
	anulowanie bool
	ochronaDo  time.Time // do tej chwili „Not SD printing” nie znaczy końca (pauza/wznowienie w toku)
}

type sesja struct {
	d      *Drukarka
	port   io.ReadWriteCloser
	linie  chan string
	blad   chan error
	koniec chan struct{}

	gotowa    bool
	m110Kiedy time.Time
	m110Proby int

	nastepny, ostatni int
	historia          map[int]string
	czekaOk           bool
	wyslanoTresc      string
	wyslanoNr         int
	wyslanoO          time.Time
	odebranoO         time.Time
	zyjeO             time.Time // ostatni znak, że drukarka zajmuje się poleceniem (wszystko poza autoraportem temperatur)
	ciszaProby        int
	odrzucona         bool // drukarka odrzuciła wysłaną linię (Resend) — najbliższe „ok” jej nie potwierdza
	resync            bool
	resyncPo          time.Time
	nazwaM27          string // nazwa pliku, którą drukarka podaje przed „SD printing byte”

	lot        []lotLinii // szybki zapis: wysłane, bez „ok” (najstarsza pierwsza)
	lotBajty   int
	drenaz     *drenaz
	jednaLinia bool // po przestoju szybkiego zapisu: jedna linia czeka na „ok”, zanim znów pójdzie kilka

	reczne     []string
	z          *zadanie
	sd         *sdDruk
	oczekujace *zlecenie
	ostatniM27 time.Time
	ostatniM73 time.Time

	zbieramListe bool
	nowaLista    []PlikSD
	listaSD      []PlikSD
	znanaLista   bool
}

func (d *Drukarka) sesja(port, znacznik string, oczekujace *zlecenie) int {
	p, err := otworzPort(port)
	if err != nil {
		d.komunikat("Nie można otworzyć portu drukarki: " + err.Error())
		return koniecBladOtwarcia
	}
	d.zapiszZnacznik(znacznik)
	d.komunikat("Otwarto port " + port)
	s := &sesja{
		d: d, port: p,
		linie: make(chan string, 256), blad: make(chan error, 2), koniec: make(chan struct{}),
		historia: map[int]string{}, nastepny: 1, odebranoO: time.Now(), oczekujace: oczekujace,
	}
	d.zm(func(st *Stan) {
		st.Polaczenie = PolCzeka
		st.Firmware, st.Model = "", ""
		st.SDDrukuje, st.SDKarta = false, false
		if oczekujace != nil {
			st.Oczekuje = oczekujace.nazwa
		}
	})
	go s.czytaj()
	defer func() {
		d.tetno.Store(0)
		close(s.koniec)
		p.Close()
		s.sprzatnij()
	}()
	s.m110Kiedy = time.Now().Add(time.Duration(d.cfg.PoOtwarciuMs) * time.Millisecond)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		d.tetno.Store(time.Now().UnixNano())
		select {
		case l := <-s.linie:
			s.odebrano(l)
		case err := <-s.blad:
			d.komunikat("Utracono połączenie z drukarką: " + err.Error())
			return koniecZerwanie
		case k := <-d.kom:
			if k.rodzaj == "rozlacz" {
				if s.z != nil {
					k.odp <- errors.New("trwa druk albo zapis na kartę — najpierw go przerwij")
					continue
				}
				k.odp <- nil
				d.komunikat("Rozłączono z drukarką")
				return koniecReczny
			}
			k.odp <- s.wykonaj(k)
		case <-tick.C:
			s.zegar()
		}
	}
}

func (s *sesja) czytaj() {
	br := bufio.NewReaderSize(s.port, 4096)
	for {
		l, err := br.ReadString('\n')
		l = strings.TrimRight(l, "\r\n\x00")
		if l != "" {
			select {
			case s.linie <- l:
			case <-s.koniec:
				return
			}
		}
		if err != nil {
			select {
			case s.blad <- err:
			case <-s.koniec:
			}
			return
		}
	}
}

func (s *sesja) pisz(l string) {
	if _, err := io.WriteString(s.port, l+"\n"); err != nil {
		select {
		case s.blad <- err:
		default:
		}
	}
}

func numerowana(nr int, tresc string) string {
	l := "N" + strconv.Itoa(nr) + " " + tresc
	var cs byte
	for i := 0; i < len(l); i++ {
		cs ^= l[i]
	}
	return l + "*" + strconv.Itoa(int(cs))
}

// doWyslania — linia z numerem i sumą. W zapisie na kartę z dodatkową „*” na końcu: drukarka obcina polecenie na
// pierwszej „*” i czyta sumę funkcją strtol (cmdqueue.cpp), więc plik na karcie się nie zmienia, a resztka linii,
// która po błędzie transmisji dojdzie już po wyczyszczeniu bufora, zawsze ma „*” i zostaje odrzucona
// („No Line Number with checksum”), zamiast trafić do pliku jako polecenie bez numeru (zdarzyło się: plik 0,9 MB miał na karcie 6 B za dużo).
func (s *sesja) doWyslania(nr int, tresc string) string {
	l := numerowana(nr, tresc)
	if z := s.z; z != nil && z.tryb == trybZapisSD && z.m28Wyslane && len(l) < maxLiniiDrukarki {
		l += "*"
	}
	return l
}

// maxLiniiDrukarki — dłuższą linię drukarka tnie (MAX_CMD_SIZE-1).
const maxLiniiDrukarki = 95

func (s *sesja) bezLotu() {
	s.lot, s.lotBajty, s.drenaz = nil, 0, nil
	s.jednaLinia = false
}

func (s *sesja) wyslijM110() {
	s.bezLotu()
	s.historia = map[int]string{}
	s.ostatni, s.nastepny = 0, 1
	s.pisz(numerowana(0, "M110 N0"))
	s.czekaOk = true
	s.odrzucona = false
	s.wyslanoTresc = "M110"
	s.wyslanoNr = 0
	s.wyslanoO = time.Now()
}

// Lista plików karty: L = długie nazwy, T = daty plików (Prusa-Firmware 3.x; starszy firmware ignoruje parametry).
const poleceniaListy = "M20 L T"

var polecenieCiche = map[string]bool{"M27": true, "M73": true, "M105": true, poleceniaListy: true}

func (s *sesja) wZapisieSD() bool {
	return s.z != nil && s.z.tryb == trybZapisSD && s.z.m28Wyslane && !s.z.m29Wyslane
}

// wyslijNastepna wysyła jedną linię (ponowienie z historii, polecenie ręczne albo z pliku).
func (s *sesja) wyslijNastepna() bool {
	if s.resync {
		if time.Now().Before(s.resyncPo) {
			return false
		}
		s.resync = false
		s.wyslijM110()
		return true
	}
	var nr int
	var tresc string
	if s.nastepny <= s.ostatni {
		nr = s.nastepny
		t, ok := s.historia[nr]
		if !ok {
			s.utrataSynchronizacji()
			return false
		}
		tresc = t
	} else {
		t, ok := s.wezNowa()
		if !ok {
			return false
		}
		nr = s.ostatni + 1
		s.ostatni = nr
		s.historia[nr] = t
		delete(s.historia, nr-historiaMax)
		tresc = t
	}
	s.nastepny = nr + 1
	s.pisz(s.doWyslania(nr, tresc))
	s.czekaOk = true
	s.odrzucona = false
	s.wyslanoTresc = tresc
	s.wyslanoNr = nr
	s.wyslanoO = time.Now()
	return true
}

func (s *sesja) wezNowa() (string, bool) {
	z := s.z
	if !s.wZapisieSD() && len(s.reczne) > 0 {
		l := s.reczne[0]
		s.reczne = s.reczne[1:]
		if !polecenieCiche[l] {
			s.d.konsola("> " + l)
		}
		return l, true
	}
	if z == nil {
		return "", false
	}
	switch z.tryb {
	case trybUSB:
		if z.koniecPliku || z.pauzaHosta || z.pauzaDrukarki || z.anulowanie {
			return "", false
		}
		return s.liniaZPliku()
	case trybZapisSD:
		if !z.m28Wyslane {
			z.m28Wyslane = true
			s.d.konsola("> M28 " + z.sdNazwa)
			return "M28 " + z.sdNazwa, true
		}
		if z.m29Wyslane {
			return "", false
		}
		if !z.m28Ok {
			s.koniecZapisu("blad", "Drukarka nie otworzyła pliku na karcie (jest karta SD?)")
			return "", false
		}
		if !z.przerwij && !z.koniecPliku {
			if l, ok := s.liniaZPliku(); ok {
				return l, true
			}
			if s.z == nil {
				return "", false
			}
		}
		z.m29Wyslane = true
		s.d.konsola("> M29")
		return "M29", true
	}
	return "", false
}

func (s *sesja) liniaZPliku() (string, bool) {
	z := s.z
	for {
		l, ok, err := z.cz.Linia()
		if err != nil {
			if z.tryb == trybUSB {
				s.koniecDruku(DrukBlad, "Błąd odczytu pliku: "+err.Error())
			} else {
				z.koniecPliku = true
				z.przerwij = true
				s.d.komunikat("Błąd odczytu pliku: " + err.Error())
			}
			return "", false
		}
		if !ok {
			z.koniecPliku = true
			return "", false
		}
		if z.tryb == trybZapisSD && pominietaNaKarcie(l) {
			s.d.konsola("! Pominięto przy zapisie na kartę: " + l)
			continue
		}
		z.linie++
		z.bajty += int64(len(l)) + 1
		if z.tryb == trybUSB && strings.HasPrefix(l, "M73 ") {
			z.m73(l)
		}
		return l, true
	}
}

func (z *zadanie) m73(l string) {
	for _, f := range strings.Fields(l)[1:] {
		if len(f) < 2 {
			continue
		}
		v, err := strconv.Atoi(f[1:])
		if err != nil {
			continue
		}
		switch f[0] {
		case 'P':
			z.m73P = v
		case 'R':
			z.m73R = v
		}
	}
}

// szybkiZapis — teraz linie pliku idą na kartę z wyprzedzeniem.
func (s *sesja) szybkiZapis() bool {
	z := s.z
	return z != nil && z.tryb == trybZapisSD && z.szybko && z.m28Ok && !z.m29Wyslane && !z.przerwij && !z.koniecPliku &&
		s.gotowa && !s.resync && s.drenaz == nil && !s.jednaLinia
}

// pompaSzybka wysyła kolejne linie pliku, póki niepotwierdzone mieszczą się w oknie (zawsze co najmniej jedną).
func (s *sesja) pompaSzybka() {
	for s.szybkiZapis() {
		nr := s.nastepny
		var tresc string
		if nr <= s.ostatni {
			t, ok := s.historia[nr]
			if !ok {
				s.utrataSynchronizacji()
				return
			}
			tresc = t
		} else {
			t, ok := s.liniaZPliku()
			if !ok {
				return // koniec pliku albo błąd odczytu: po ostatnim „ok” M29 pójdzie zwykłą drogą
			}
			nr = s.ostatni + 1
			s.ostatni = nr
			s.historia[nr] = t
			delete(s.historia, nr-historiaMax)
			tresc = t
		}
		l := s.doWyslania(nr, tresc)
		dl := len(l) + 1
		if len(s.lot) > 0 && s.lotBajty+dl > oknoBajtow {
			return // nie mieści się w buforze drukarki — czeka w historii na kolejne „ok”
		}
		s.nastepny = nr + 1
		s.pisz(l)
		s.lot = append(s.lot, lotLinii{nr, dl})
		s.lotBajty += dl
		s.czekaOk = true
		s.odrzucona = false
		s.wyslanoTresc, s.wyslanoNr, s.wyslanoO = tresc, nr, time.Now()
	}
}

func (s *sesja) pompa() {
	if !s.gotowa || s.drenaz != nil {
		return
	}
	if len(s.lot) > 0 || s.szybkiZapis() {
		s.pompaSzybka()
		if len(s.lot) > 0 {
			return
		}
		// nic w drodze: dalej zwykłą drogą (M29 po końcu pliku, przerwanie, tryb wolny)
	}
	if s.czekaOk {
		return
	}
	if s.wyslijNastepna() {
		return
	}
	if s.z != nil && s.z.tryb == trybUSB && s.z.koniecPliku && !s.z.anulowanie {
		s.koniecDruku(DrukKoniec, "Wydruk zakończony")
	}
}

var (
	reTempT  = regexp.MustCompile(`(?:^|\s)T:\s*(-?\d+(?:\.\d+)?)(?:\s*/\s*(-?\d+(?:\.\d+)?))?`)
	reTempB  = regexp.MustCompile(`(?:^|\s)B:\s*(-?\d+(?:\.\d+)?)(?:\s*/\s*(-?\d+(?:\.\d+)?))?`)
	reResend = regexp.MustCompile(`^(?:Resend|rs)[: ]\s*N?(\d+)`)
	reSD     = regexp.MustCompile(`SD printing byte (\d+)\s*/\s*(\d+)`)
	reM73    = regexp.MustCompile(`NORMAL MODE: Percent done: (-?\d+); print time remaining in mins: (-?\d+)`)
)

func liniaCicha(l string) bool {
	return l == "ok" || strings.HasPrefix(l, "ok ") || strings.Contains(l, "busy:") ||
		strings.HasPrefix(l, "Not SD printing") || strings.HasPrefix(l, "SD printing byte") ||
		strings.HasPrefix(l, "NORMAL MODE") || strings.HasPrefix(l, "SILENT MODE")
}

func (s *sesja) odebrano(l string) {
	now := time.Now()
	s.odebranoO = now
	temp := strings.Contains(l, "T:") && (strings.HasPrefix(l, "T:") || strings.HasPrefix(l, "ok T:") || strings.Contains(l, " B:"))
	if temp {
		s.temperatury(l)
	}
	// Autoraport temperatur (M155) przychodzi co 2 s niezależnie od poleceń, więc nie dowodzi, że
	// drukarka dostała naszą linię. Postęp grzania przy M109/M190 („T:… E:0 W:…”) już tak.
	if !temp || strings.HasPrefix(l, "ok") || strings.Contains(l, " E:") {
		s.zyjeO = now
	}
	if s.zbieramListe && l != "start" {
		s.liniaListy(l)
		return
	}
	if s.z == nil && nazwaPlikuDruku(l) {
		s.nazwaM27 = l // M27: pierwsza linia to nazwa drukowanego pliku
		return
	}
	if !temp && !liniaCicha(l) {
		s.d.konsola("< " + l)
	}
	switch {
	case l == "ok" || strings.HasPrefix(l, "ok "):
		s.ok()
	case reResend.MatchString(l):
		n, _ := strconv.Atoi(reResend.FindStringSubmatch(l)[1])
		s.resend(n)
	case strings.Contains(l, "//action:") || strings.Contains(l, "// action:"):
		i := strings.Index(l, "action:")
		s.akcja(strings.TrimSpace(l[i+7:]))
	case l == "start":
		s.restartDrukarki()
	case strings.HasPrefix(l, "Error:") || strings.HasPrefix(l, "!!"):
		s.bladDrukarki(l)
	case strings.Contains(l, "busy:"):
		z := strings.TrimSpace(l[strings.Index(l, "busy:")+5:])
		s.d.zm(func(st *Stan) { st.Zajeta = z; st.ZajetaCzas = now.Unix() })
	case strings.HasPrefix(l, "SD printing byte"):
		s.sdPostep(l)
	case strings.HasPrefix(l, "Not SD printing") || strings.Contains(l, "SD print paused"):
		s.sdNieDrukuje(strings.Contains(l, "paused"))
	case strings.HasPrefix(l, "NORMAL MODE"):
		if m := reM73.FindStringSubmatch(l); m != nil && s.sd != nil {
			r, _ := strconv.Atoi(m[2])
			s.d.zm(func(st *Stan) {
				if st.Druk != nil && st.Druk.Zrodlo == "sd" {
					st.Druk.PozostaloMin = r
				}
			})
		}
	case strings.HasPrefix(l, "Begin file list"):
		s.zbieramListe = true
		s.nowaLista = nil
	case strings.HasPrefix(l, "Writing to file"):
		if s.z != nil && s.z.tryb == trybZapisSD {
			s.z.m28Ok = true
		}
	case strings.HasPrefix(l, "Done saving file"):
		// Prusa-Firmware po M29 zamyka plik i nie wysyła „ok” (Marlin_main.cpp loop) — to jest potwierdzenie M29.
		if z := s.z; z != nil && z.tryb == trybZapisSD && z.m29Wyslane && s.czekaOk && s.wyslanoTresc == "M29" && len(s.lot) == 0 {
			s.czekaOk = false
			s.ciszaProby = 0
			s.zapisZakonczony()
			s.pompa()
		}
	case strings.HasPrefix(l, "Full RX Buffer"):
		// drukarka wyczyściła bufor bez prośby o powtórzenie — mogła zostać resztka linii
		if z := s.z; z != nil && z.tryb == trybZapisSD && z.m28Wyslane && !z.m29Wyslane {
			z.szybko = false
			s.d.konsola("! Drukarka zgłosiła pełny bufor — reszta pliku po jednej linii, długość pliku sprawdzę po zapisie")
		}
	case strings.HasPrefix(strings.ToLower(l), "open failed"):
		if s.sd != nil && !s.sd.widziany {
			s.koniecSD(DrukBlad, "Drukarka nie otworzyła pliku z karty")
		}
	case strings.HasPrefix(l, "Done printing file"):
		if s.sd != nil {
			s.koniecSD(DrukKoniec, "Wydruk z karty zakończony")
		}
	case strings.HasPrefix(l, "FIRMWARE_NAME:"):
		fw := l[len("FIRMWARE_NAME:"):]
		if i := strings.Index(fw, " FIRMWARE_URL"); i >= 0 {
			fw = fw[:i]
		}
		fw = strings.TrimSuffix(strings.TrimSpace(fw), " based on Marlin")
		model := ""
		if i := strings.Index(l, "MACHINE_TYPE:"); i >= 0 {
			model = l[i+13:]
			if j := strings.Index(model, " EXTRUDER_COUNT"); j >= 0 {
				model = model[:j]
			}
		}
		s.d.zm(func(st *Stan) { st.Firmware = fw; st.Model = strings.TrimSpace(model) })
	}
	// Drukarka „ożyła”, a my czekamy na powitanie — przyspiesz M110.
	if !s.gotowa && !s.czekaOk && l != "start" && !s.m110Kiedy.IsZero() && s.m110Kiedy.Sub(now) > 500*time.Millisecond {
		s.m110Kiedy = now.Add(300 * time.Millisecond)
	}
}

// nazwaPlikuDruku — linia z samą nazwą pliku G-code (M27 podaje ją przed postępem druku z karty).
func nazwaPlikuDruku(l string) bool {
	m := strings.ToLower(l)
	if strings.ContainsAny(l, ":=") || strings.HasPrefix(m, "echo") || strings.HasPrefix(m, "open failed") ||
		strings.HasPrefix(m, "file opened") || strings.HasPrefix(m, "writing to file") || strings.HasPrefix(m, "file deleted") {
		return false
	}
	for _, k := range []string{".gcode", ".gco", ".g"} {
		if strings.HasSuffix(m, k) {
			return true
		}
	}
	return false
}

// nazwaSDBezpieczna — nazwa z listy karty, której nie trzeba się bać na stronie i w poleceniach.
func nazwaSDBezpieczna(n string) bool {
	if n == "" || len(n) > 64 {
		return false
	}
	for _, r := range n {
		if r < 0x21 || r > 0x7e || strings.ContainsRune("'\"\\<>`&;*", r) {
			return false
		}
	}
	return true
}

func (s *sesja) temperatury(l string) {
	t := reTempT.FindStringSubmatch(l)
	b := reTempB.FindStringSubmatch(l)
	now := time.Now().Unix()
	f := func(x string) float64 { v, _ := strconv.ParseFloat(x, 64); return v }
	s.d.zm(func(st *Stan) {
		if t != nil {
			st.Temp.Dysza = f(t[1])
			if t[2] != "" {
				st.Temp.DyszaCel = f(t[2])
			}
		}
		if b != nil {
			st.Temp.Stol = f(b[1])
			if b[2] != "" {
				st.Temp.StolCel = f(b[2])
			}
		}
		st.TempCzas = now
		s.d.hist.Dodaj(now, st.Temp)
	})
}

// dataFat — data pliku z M20 T (data FAT << 16 | czas FAT) jako „RRRR-MM-DD GG:MM”; pusta, gdy niewiarygodna
// (plik zapisany przez samą drukarkę dostaje 1.01.2000 — drukarka nie ma zegara).
func dataFat(v uint32) string {
	d, t := v>>16, v&0xffff
	y, mo, dz := 1980+int(d>>9), int(d>>5&15), int(d&31)
	h, mi := int(t>>11), int(t>>5&63)
	if y < 2010 || mo < 1 || mo > 12 || dz < 1 || dz > 31 || h > 23 || mi > 59 {
		return ""
	}
	return fmt.Sprintf("%04d-%02d-%02d %02d:%02d", y, mo, dz, h, mi)
}

// czystyTekst — tekst z drukarki nadający się do pokazania: poprawny UTF-8, bez znaków sterujących, najwyżej 120 znaków.
func czystyTekst(t string) string {
	t = strings.ToValidUTF8(t, "?")
	var b strings.Builder
	n := 0
	for _, r := range t {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if n++; n > 120 {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func (s *sesja) liniaListy(l string) {
	if strings.HasPrefix(l, "End file list") {
		s.zbieramListe = false
		for i := range s.nowaLista {
			if w, ok := s.d.mag.KartaPoNazwieSD(s.nowaLista[i].Nazwa); ok {
				s.nowaLista[i].Opis = w.Nazwa
				s.nowaLista[i].Kiedy = w.Kiedy
			}
		}
		s.listaSD = s.nowaLista
		s.znanaLista = true
		lista := append([]PlikSD(nil), s.listaSD...)
		s.d.zm(func(st *Stan) { st.SDPliki = lista; st.SDKarta = true })
		s.sprawdzZapis(true)
		s.poLiscie()
		return
	}
	if l == "ok" || strings.HasPrefix(l, "ok ") || strings.HasPrefix(l, "T:") {
		if l == "ok" || strings.HasPrefix(l, "ok ") {
			s.ok()
		}
		return
	}
	// M20 L: wejście i wyjście z katalogu to osobne linie (pliki w nim mają w nazwie ścieżkę)
	if strings.HasPrefix(l, "DIR_ENTER") || strings.HasPrefix(l, "DIR_EXIT") {
		return
	}
	// „NAZWA.GCO rozmiar [0xDATA] ["długa nazwa"]”
	dluga := ""
	if i := strings.IndexByte(l, '"'); i >= 0 {
		if j := strings.LastIndexByte(l, '"'); j > i {
			dluga = czystyTekst(l[i+1 : j])
		}
		l = l[:i]
	}
	f := strings.Fields(l)
	if len(f) == 0 {
		return
	}
	n := strings.TrimPrefix(f[0], "/")
	up := strings.ToUpper(n)
	if !(strings.HasSuffix(up, ".GCO") || strings.HasSuffix(up, ".G") || strings.HasSuffix(up, ".GCODE")) || !nazwaSDBezpieczna(n) {
		return
	}
	var r int64
	if len(f) > 1 {
		r, _ = strconv.ParseInt(f[1], 10, 64)
	}
	p := PlikSD{Nazwa: n, Rozmiar: r}
	if len(f) > 2 && strings.HasPrefix(f[2], "0x") {
		if v, err := strconv.ParseUint(f[2][2:], 16, 32); err == nil {
			p.DataFat = dataFat(uint32(v))
		}
	}
	krotka := n
	if i := strings.LastIndexByte(n, '/'); i >= 0 {
		krotka = n[i+1:]
	}
	if dluga != "" && !strings.EqualFold(dluga, krotka) {
		p.Dluga = dluga
	}
	if len(s.nowaLista) < 200 {
		s.nowaLista = append(s.nowaLista, p)
	}
}

func (s *sesja) ok() {
	if s.drenaz != nil {
		s.drenaz.ok++
		s.drenaz.cisza = time.Now()
		s.sprawdzDrenaz()
		return
	}
	if len(s.lot) > 0 {
		// szybki zapis: „ok” za najstarszą linię w drodze
		s.lotBajty -= s.lot[0].dl
		s.lot = s.lot[1:]
		s.ciszaProby = 0
		s.wyslanoO = time.Now()
		if len(s.lot) == 0 {
			s.lot, s.lotBajty, s.czekaOk = nil, 0, false
		}
		s.pompa()
		return
	}
	if !s.czekaOk {
		return
	}
	s.czekaOk = false
	s.ciszaProby = 0
	if s.odrzucona {
		// „ok” po „Resend:” — linia nie została wykonana, wyślemy ją jeszcze raz
		s.odrzucona = false
		s.pompa()
		return
	}
	s.jednaLinia = false
	switch t := s.wyslanoTresc; {
	case t == "M110" && !s.gotowa:
		s.gotowe()
	case t == "M602":
		if s.z != nil {
			s.z.pauzaDrukarki = false
		}
	case t == "M29":
		// zwykle M29 potwierdza „Done saving file.”; „ok” tu to nadmiarowe „ok” sprzed (np. po resztce linii)
		if s.z != nil && s.z.tryb == trybZapisSD {
			s.zapisZakonczony()
		}
	case t == poleceniaListy && !s.znanaLista:
		// brak listy przed „ok” = brak karty (albo nie da się jej odczytać)
		s.listaSD = nil
		s.znanaLista = true
		s.d.zm(func(st *Stan) { st.SDPliki = nil; st.SDKarta = false })
		s.sprawdzZapis(false)
		s.poLiscie()
	}
	s.pompa()
}

// poLiscie uruchamia zlecenie na kartę, które czekało na listę plików z karty.
func (s *sesja) poLiscie() {
	if s.oczekujace != nil && s.gotowa && s.z == nil {
		o := *s.oczekujace
		s.oczekujace = nil
		s.d.zm(func(st *Stan) { st.Oczekuje = "" })
		if err := s.zlec(o); err != nil {
			s.d.komunikat("Nie uruchomiono „" + o.nazwa + "”: " + err.Error())
		}
	}
}

func (s *sesja) resend(n int) {
	s.d.zm(func(st *Stan) {
		st.Ponowienia++
		if st.Druk != nil && s.z != nil && s.z.tryb == trybUSB {
			st.Druk.Ponowienia++
		}
	})
	if s.drenaz != nil {
		s.drenaz.rs++
		s.drenaz.cisza = time.Now()
		return // kolejne linie z lotu odrzucone (numer się nie zgadza) — czekamy na ciszę
	}
	if len(s.lot) > 0 {
		s.zacznijDrenaz(n)
		return
	}
	// Linia czekająca na „ok” jest wykonana tylko wtedy, gdy drukarka chce już następnej.
	s.odrzucona = s.czekaOk && n != s.wyslanoNr+1
	switch {
	case n < 1:
	case n == s.ostatni+1:
		s.nastepny = n // drukarka ma już wszystko (np. zdublowana linia) — jedziemy dalej
	case n > s.ostatni+1:
		s.resync = true // inna numeracja niż nasza — zacznij od nowa
		s.resyncPo = time.Now()
	default:
		if _, ok := s.historia[n]; !ok {
			s.utrataSynchronizacji()
			return
		}
		s.nastepny = n
	}
}

// zacznijDrenaz — Resend w szybkim zapisie: drukarka przyjęła linie z lotu przed n (dadzą jeszcze swoje „ok”), linię n
// odrzuciła, a dalsze przepadły przy czyszczeniu bufora albo zostaną odrzucone. Reszta pliku pójdzie po jednej linii.
func (s *sesja) zacznijDrenaz(n int) {
	przyjete := 0
	for _, l := range s.lot {
		if l.nr < n {
			przyjete++
		}
	}
	s.drenaz = &drenaz{n: n, przyjete: przyjete, rs: 1, cisza: time.Now()}
	if z := s.z; z != nil && z.tryb == trybZapisSD {
		s.bladSzybkiego(fmt.Sprintf("Błąd transmisji przy linii %d", n))
	}
}

// bladSzybkiego liczy błąd w szybkim zapisie; po 5 błędach reszta pliku idzie po jednej linii.
func (s *sesja) bladSzybkiego(co string) {
	z := s.z
	z.ponowienia++
	if z.szybko && z.ponowienia >= maxBledowSzybko {
		z.szybko = false
		s.d.konsola(fmt.Sprintf("! %s — to już %d. błąd, reszta pliku po jednej linii", co, z.ponowienia))
		return
	}
	s.d.konsola("! " + co + " — powtarzam od tej linii")
}

const maxBledowSzybko = 5

// sprawdzDrenaz kończy drenaż, gdy przyszły „ok” za wszystkie przyjęte linie i od 0,5 s jest cisza (albo po 2 s ciszy).
func (s *sesja) sprawdzDrenaz() {
	d := s.drenaz
	if d == nil {
		return
	}
	cicho := time.Since(d.cisza)
	netto := d.ok - d.rs
	if !(netto >= d.przyjete && cicho >= 500*time.Millisecond) && cicho < 2*time.Second {
		return
	}
	s.bezLotu()
	s.czekaOk = false
	if z := s.z; netto > d.przyjete && z != nil && z.tryb == trybZapisSD {
		// „ok” bez pary: drukarka mogła przyjąć coś bez numeru — rozstrzygnie długość pliku na karcie po zapisie
		s.d.konsola("! Drukarka potwierdziła więcej linii, niż przyjęła — długość pliku sprawdzę po zapisie")
	}
	if _, ok := s.historia[d.n]; d.n < 1 || d.n > s.ostatni+1 || (!ok && d.n <= s.ostatni) {
		s.utrataSynchronizacji()
		return
	}
	s.nastepny = d.n
	s.wyslanoO = time.Now()
	s.pompa()
}

func (s *sesja) utrataSynchronizacji() {
	s.bezLotu()
	if z := s.z; z != nil {
		switch {
		case z.tryb == trybUSB:
			s.koniecDruku(DrukBlad, "Utracono synchronizację linii z drukarką")
		case z.m28Wyslane && !z.m29Wyslane:
			// Drukarka wciąż zapisuje na kartę wszystko, co dostaje — po M110 zamykamy plik (M29) i usuwamy go (M30).
			z.przerwij, z.szybko = true, false
			s.d.komunikat("Utracono synchronizację linii z drukarką — przerywam zapis na kartę")
		default:
			s.koniecZapisu("blad", "Utracono synchronizację linii z drukarką")
		}
	}
	s.resync = true
	s.resyncPo = time.Now().Add(time.Second)
}

func (s *sesja) gotowe() {
	s.gotowa = true
	s.m110Proby = 0
	s.m110Kiedy = time.Time{}
	s.znanaLista = false
	s.reczne = append([]string{"M115", "M155 S2", poleceniaListy, "M27"}, s.reczne...)
	s.ostatniM27 = time.Now()
	s.d.zm(func(st *Stan) { st.Polaczenie = PolGotowa })
	s.d.komunikat("Drukarka gotowa")
	if s.oczekujace != nil && s.oczekujace.tryb == "drukuj" {
		o := *s.oczekujace
		s.oczekujace = nil
		s.d.zm(func(st *Stan) { st.Oczekuje = "" })
		if err := s.zlec(o); err != nil {
			s.d.komunikat("Nie uruchomiono „" + o.nazwa + "”: " + err.Error())
		}
	}
	// zlecenia na kartę ruszą po liście plików z karty (M20)
}

func (s *sesja) zlec(o zlecenie) error {
	if !s.gotowa || (o.tryb != "drukuj" && !s.znanaLista) {
		if s.oczekujace != nil && s.oczekujace.nazwa != o.nazwa {
			return errors.New("inne zlecenie już czeka na drukarkę")
		}
		s.oczekujace = &o
		s.d.zm(func(st *Stan) { st.Oczekuje = o.nazwa })
		if s.gotowa {
			s.reczne = append(s.reczne, poleceniaListy)
			s.pompa()
		}
		return nil
	}
	if s.z != nil {
		return errors.New("drukarka jest zajęta (trwa druk albo zapis na kartę)")
	}
	if s.sd != nil {
		return errors.New("drukarka drukuje z karty SD")
	}
	if o.tryb != "drukuj" {
		if m, err := s.d.mag.Meta(o.nazwa); err == nil && s.naKarcie(m) {
			if o.tryb == "na-karte-drukuj" {
				s.d.komunikat("Plik jest już na karcie jako " + m.SDNazwa + " — drukuję bez kopiowania")
				s.startSD(m.SDNazwa, o.nazwa)
				s.pompa()
			} else {
				s.d.komunikat("Plik jest już na karcie jako " + m.SDNazwa)
			}
			s.kopiaZRoutera(o.nazwa, m)
			s.usunZRoutera(o.nazwa, m.Wgrany, "jest już na karcie")
			return nil
		}
	}
	cz, meta, err := s.d.mag.Otworz(o.nazwa)
	if err != nil {
		return err
	}
	s.d.mag.Uzyj(o.nazwa)
	z := &zadanie{nazwa: o.nazwa, meta: meta, cz: cz, start: time.Now(), m73P: -1, m73R: -1}
	s.z = z
	if o.tryb == "drukuj" {
		z.tryb = trybUSB
		klucz := ""
		if s.naKarcie(meta) {
			s.kopiaZRoutera(o.nazwa, meta)
			klucz = strings.ToUpper(meta.SDNazwa)
		}
		bajty := meta.BajtyBezKom + meta.Linie
		s.d.zm(func(st *Stan) {
			st.Druk = &StanDruku{Zrodlo: "usb", Plik: o.nazwa, Stan: DrukDrukuje, PozostaloMin: -1, Start: z.start.Unix(), LinieRazem: meta.Linie,
				SDNazwa: klucz, Bajt: new(int64), Bajty: &bajty}
		})
		s.d.komunikat("Start druku przez USB: " + o.nazwa)
	} else {
		z.tryb = trybZapisSD
		z.sdNazwa = s.nazwaSD(meta)
		s.d.kopie.Usun(z.sdNazwa) // pod tą nazwą powstaje nowy plik
		z.drukujPo = o.tryb == "na-karte-drukuj"
		z.trybZlecenia = o.tryb
		z.szybko = s.d.cfg.Szybki() && !o.wolno
		z.szybkiStart = z.szybko
		z.proba = max(o.proba, 1)
		s.d.zm(func(st *Stan) {
			st.Zapis = &StanZapisu{Plik: o.nazwa, SDNazwa: z.sdNazwa, Stan: "zapis", LinieRazem: meta.Linie, Start: z.start.Unix(),
				DrukujPo: z.drukujPo, Szybki: z.szybko}
		})
		jak := "szybko"
		if !z.szybko {
			jak = "po jednej linii"
		}
		s.d.komunikat(fmt.Sprintf("Zapis na kartę (%s): %s → %s", jak, o.nazwa, z.sdNazwa))
	}
	s.pompa()
	return nil
}

// nazwaSD — krótka nazwa 8.3 (np. KOSTKA01.GCO), bez kolizji z plikami na karcie.
func (s *sesja) nazwaSD(meta MetaPliku) string {
	zajete := map[string]bool{}
	for _, p := range s.listaSD {
		zajete[strings.ToUpper(p.Nazwa)] = true
	}
	if meta.SDNazwa != "" && !zajete[strings.ToUpper(meta.SDNazwa)] {
		return meta.SDNazwa
	}
	var base []rune
	for _, r := range strings.ToUpper(strings.TrimSuffix(meta.Nazwa, filepath.Ext(meta.Nazwa))) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			base = append(base, r)
			if len(base) == 6 {
				break
			}
		}
	}
	b := string(base)
	if b == "" {
		b = "WIFI"
	}
	for i := 1; i < 100; i++ {
		n := fmt.Sprintf("%s%02d.GCO", b, i)
		if !zajete[n] {
			return n
		}
	}
	return "WIFI99.GCO"
}

// naKarcie — plik był już skopiowany i na karcie leży plik tej samej nazwy i dokładnie tej długości
// (drukarka zapisuje każdą linię z CR LF).
func (s *sesja) naKarcie(m MetaPliku) bool {
	if m.SDNazwa == "" {
		return false
	}
	for _, p := range s.listaSD {
		if strings.EqualFold(p.Nazwa, m.SDNazwa) {
			return p.Rozmiar == m.BajtyBezKom+m.Linie
		}
	}
	return false
}

// zapisZakonczony — drukarka zamknęła plik (M29). Zanim plik uznamy za gotowy (i zaczniemy z niego drukować),
// lista karty musi pokazać go z dokładnie taką długością, jaką wysłaliśmy (każda linia z CR LF): resztka linii
// przyjęta po błędzie transmisji wydłuża plik (zdarzyło się: plik 0,9 MB miał na karcie 6 B za dużo).
func (s *sesja) zapisZakonczony() {
	z := s.z
	if z.sprawdzanie {
		return
	}
	if z.przerwij {
		s.reczne = append(s.reczne, "M30 "+z.sdNazwa, poleceniaListy)
		s.koniecZapisu("przerwany", "Przerwano zapis na kartę (częściowy plik usunięty)")
		return
	}
	if z.uszkodzony {
		s.zapisUszkodzony("po błędzie transmisji drukarka przyjęła resztkę linii")
		return
	}
	z.sprawdzanie = true
	z.sprawdzOd = time.Now()
	s.znanaLista = false
	s.reczne = append([]string{poleceniaListy}, s.reczne...)
	s.d.zm(func(st *Stan) {
		if st.Zapis != nil {
			st.Zapis.Komunikat = "Sprawdzam plik na karcie…"
		}
	})
}

// sprawdzZapis — lista karty po M29 (karta=false: drukarka nie podała listy).
func (s *sesja) sprawdzZapis(karta bool) {
	z := s.z
	if z == nil || z.tryb != trybZapisSD || !z.sprawdzanie {
		return
	}
	z.sprawdzanie = false
	if !karta {
		s.koniecZapisu("blad", "Po zapisie drukarka nie podała listy karty — wydruk nie ruszył, plik został w pamięci routera")
		return
	}
	oczek := z.bajty + int64(z.linie)
	jest := int64(-1)
	for _, p := range s.listaSD {
		if strings.EqualFold(p.Nazwa, z.sdNazwa) {
			jest = p.Rozmiar
		}
	}
	switch {
	case jest == oczek:
		s.zapisPoprawny()
	case jest < 0 && len(s.listaSD) >= 200:
		s.d.konsola("! Na karcie ponad 200 plików — nie sprawdzono długości " + z.sdNazwa)
		s.zapisPoprawny()
	case jest < 0:
		s.zapisUszkodzony("pliku nie ma na liście karty")
	default:
		s.zapisUszkodzony(fmt.Sprintf("na karcie %d B zamiast %d B", jest, oczek))
	}
}

func (s *sesja) zapisPoprawny() {
	z := s.z
	kiedy, rozmiar := time.Now().Unix(), z.bajty+int64(z.linie)
	s.d.mag.ZapamietajKarte(WpisKarty{SDNazwa: z.sdNazwa, Nazwa: z.nazwa, Skrot: z.meta.Skrot, Bajty: rozmiar, Kiedy: kiedy})
	// kopia do podglądu — póki plik jest jeszcze w użyciu (nikt go nie podmieni)
	s.d.kopie.Zachowaj(s.d.mag.plikGz(z.nazwa), MetaKopii{Nazwa: z.sdNazwa, Rozmiar: rozmiar, Kiedy: kiedy, Opis: z.nazwa})
	czas := time.Since(z.start)
	jak := "szybki zapis"
	switch {
	case !z.szybkiStart:
		jak = "po jednej linii"
	case !z.szybko:
		jak = fmt.Sprintf("szybki zapis, po błędach transmisji dokończony po jednej linii (ponowień %d)", z.ponowienia)
	case z.ponowienia > 0:
		jak = fmt.Sprintf("szybki zapis, ponowień %d", z.ponowienia)
	}
	if z.proba > 1 {
		jak += ", druga próba"
	}
	kom := fmt.Sprintf("Zapisano na kartę jako %s w %s (%.1f kB/s, %s; długość sprawdzona)", z.sdNazwa, czas.Round(time.Second),
		float64(z.bajty)/1024/czas.Seconds(), jak)
	drukuj, nazwa, sdn := z.drukujPo, z.nazwa, z.sdNazwa
	s.koniecZapisu("gotowe", kom)
	s.usunZRoutera(nazwa, z.meta.Wgrany, "skopiowany na kartę")
	s.opisyListy()
	if drukuj {
		s.startSD(sdn, nazwa)
	}
}

// zapisUszkodzony — plik na karcie różni się od wysłanego: usuwamy go i (raz) kopiujemy jeszcze raz, po jednej linii.
func (s *sesja) zapisUszkodzony(powod string) {
	z := s.z
	s.reczne = append(s.reczne, "M30 "+z.sdNazwa, poleceniaListy)
	s.znanaLista = false // powtórka ruszy po liście karty już bez usuniętego pliku
	if z.proba < 2 && s.oczekujace == nil {
		o := zlecenie{nazwa: z.nazwa, tryb: z.trybZlecenia, wolno: true, proba: z.proba + 1}
		s.koniecZapisu("blad", "Plik na karcie różni się od wysłanego ("+powod+") — usuwam go i kopiuję jeszcze raz, po jednej linii")
		s.oczekujace = &o
		s.d.zm(func(st *Stan) { st.Oczekuje = o.nazwa })
		return
	}
	s.koniecZapisu("blad", "Nie udało się bez błędów skopiować pliku na kartę ("+powod+") — usunięty z karty, wydruk nie ruszył; plik został w pamięci routera")
}

// opisyListy — oryginalne nazwy i daty (indeks karty) w liście plików karty, po dopisaniu nowego pliku do indeksu.
func (s *sesja) opisyListy() {
	for i := range s.listaSD {
		if w, ok := s.d.mag.KartaPoNazwieSD(s.listaSD[i].Nazwa); ok {
			s.listaSD[i].Opis = w.Nazwa
			s.listaSD[i].Kiedy = w.Kiedy
		}
	}
	lista := append([]PlikSD(nil), s.listaSD...)
	s.d.zm(func(st *Stan) { st.SDPliki = lista })
}

func (s *sesja) startSD(sdNazwa, opis string) {
	s.reczne = append(s.reczne, "M23 "+sdNazwa, "M24")
	now := time.Now()
	s.sd = &sdDruk{nazwa: sdNazwa, opis: opis, start: now, ochronaDo: now.Add(20 * time.Second)}
	plik := opis
	if plik == "" {
		plik = sdNazwa
	}
	s.d.zm(func(st *Stan) {
		st.Druk = &StanDruku{Zrodlo: "sd", Plik: plik, Stan: DrukDrukuje, PozostaloMin: -1, Start: now.Unix(), SDNazwa: strings.ToUpper(sdNazwa)}
		st.SDDrukuje = true
	})
	s.d.komunikat("Start druku z karty: " + sdNazwa)
	s.ostatniM27 = now
	s.ostatniM73 = now
}

func (s *sesja) opisSD(sdNazwa string) string {
	for _, p := range s.listaSD {
		if strings.EqualFold(p.Nazwa, sdNazwa) {
			return p.Opis
		}
	}
	return ""
}

func (s *sesja) sdPostep(l string) {
	m := reSD.FindStringSubmatch(l)
	if m == nil {
		return
	}
	x, _ := strconv.ParseInt(m[1], 10, 64)
	y, _ := strconv.ParseInt(m[2], 10, 64)
	pct := 0.0
	if y > 0 {
		pct = 100 * float64(x) / float64(y)
	}
	now := time.Now()
	nazwa := strings.TrimPrefix(s.nazwaM27, "/")
	s.nazwaM27 = ""
	if s.sd == nil {
		s.sd = &sdDruk{start: now, nazwa: s.nazwa83(nazwa)}
		plik := "plik z karty SD"
		if nazwa != "" {
			plik = nazwa
			if o := s.opisSD(nazwa); o != "" {
				plik = o
			}
		}
		s.d.zm(func(st *Stan) {
			st.Druk = &StanDruku{Zrodlo: "sd", Plik: plik, Stan: DrukDrukuje, PozostaloMin: -1, Start: now.Unix()}
		})
		s.d.komunikat("Drukarka drukuje z karty SD: " + plik)
		s.ostatniM73 = time.Time{}
	}
	if s.sd.nazwa == "" && nazwa != "" {
		s.sd.nazwa = s.nazwa83(nazwa)
	}
	s.sd.widziany = true
	s.sd.procent = pct
	anul := s.sd.anulowanie
	pauza := s.sd.pauza
	sdn := strings.ToUpper(s.sd.nazwa)
	s.d.zm(func(st *Stan) {
		st.SDDrukuje = true
		if st.Druk != nil && st.Druk.Zrodlo == "sd" {
			st.Druk.Procent = pct
			st.Druk.Bajt, st.Druk.Bajty = &x, &y
			if st.Druk.SDNazwa == "" {
				st.Druk.SDNazwa = sdn
			}
			switch {
			case anul:
				st.Druk.Stan = DrukAnulowanie
			case pauza:
				st.Druk.Stan = DrukPauza
			default:
				st.Druk.Stan = DrukDrukuje
			}
		}
	})
}

func (s *sesja) sdNieDrukuje(pauza bool) {
	if s.sd == nil {
		s.d.zm(func(st *Stan) { st.SDDrukuje = false })
		return
	}
	if pauza {
		s.sd.pauza = true
		s.d.zm(func(st *Stan) {
			if st.Druk != nil && st.Druk.Zrodlo == "sd" {
				st.Druk.Stan = DrukPauza
			}
		})
		return
	}
	if s.sd.pauza || time.Now().Before(s.sd.ochronaDo) {
		return
	}
	if !s.sd.widziany {
		s.koniecSD(DrukBlad, "Drukarka nie zaczęła druku z karty")
		return
	}
	if s.sd.procent >= 99.5 && !s.sd.anulowanie {
		s.koniecSD(DrukKoniec, "Wydruk z karty zakończony")
	} else {
		s.koniecSD(DrukAnulowany, "Druk z karty przerwany")
	}
}

func (s *sesja) akcja(a string) {
	switch {
	case a == "pause": // panel drukarki prosi o pauzę druku USB
		if s.z != nil && s.z.tryb == trybUSB && !s.z.pauzaHosta && !s.z.anulowanie {
			s.pauza()
			s.d.komunikat("Pauza z panelu drukarki")
		}
	case a == "paused":
		if s.z != nil && s.z.tryb == trybUSB {
			s.z.pauzaDrukarki = true
		}
		if s.sd != nil {
			s.sd.pauza = true
			s.d.zm(func(st *Stan) {
				if st.Druk != nil && st.Druk.Zrodlo == "sd" {
					st.Druk.Stan = DrukPauza
				}
			})
		}
	case a == "resume": // panel drukarki prosi o wznowienie druku USB
		if s.z != nil && s.z.tryb == trybUSB && s.z.pauzaHosta {
			s.wznow()
			s.d.komunikat("Wznowienie z panelu drukarki")
		}
	case a == "resumed":
		if s.z != nil && s.z.tryb == trybUSB {
			s.z.pauzaDrukarki = false
		}
		if s.sd != nil {
			s.sd.pauza = false
			s.sd.ochronaDo = time.Now().Add(15 * time.Second)
			s.d.zm(func(st *Stan) {
				if st.Druk != nil && st.Druk.Zrodlo == "sd" {
					st.Druk.Stan = DrukDrukuje
				}
			})
		}
		s.pompa()
	case a == "cancel":
		s.anulowanoNaDrukarce()
	}
}

func (s *sesja) anulowanoNaDrukarce() {
	if s.z != nil && s.z.tryb == trybUSB {
		kom := "Anulowano na panelu drukarki"
		if s.z.anulowanie {
			kom = "Anulowano"
		}
		s.koniecDruku(DrukAnulowany, kom)
	}
	if s.sd != nil {
		kom := "Druk z karty anulowany na panelu drukarki"
		if s.sd.anulowanie {
			kom = "Druk z karty anulowany"
		}
		s.koniecSD(DrukAnulowany, kom)
	}
	// Drukarka wyczyściła kolejkę — numeracja linii mogła się rozjechać.
	s.bezLotu()
	s.czekaOk = false
	s.reczne = nil
	s.resync = true
	s.resyncPo = time.Now().Add(1500 * time.Millisecond)
}

func (s *sesja) pauza() error {
	if s.z != nil && s.z.tryb == trybUSB {
		if s.z.pauzaHosta || s.z.anulowanie {
			return errors.New("druk już jest wstrzymany")
		}
		s.z.pauzaHosta = true
		s.reczne = append([]string{"M601"}, s.reczne...)
		s.d.zm(func(st *Stan) {
			if st.Druk != nil {
				st.Druk.Stan = DrukPauza
			}
		})
		s.d.komunikat("Pauza")
		s.pompa()
		return nil
	}
	if s.sd != nil {
		if s.sd.pauza || s.sd.anulowanie {
			return errors.New("druk już jest wstrzymany")
		}
		s.sd.pauza = true
		s.reczne = append([]string{"M601"}, s.reczne...)
		s.d.zm(func(st *Stan) {
			if st.Druk != nil {
				st.Druk.Stan = DrukPauza
			}
		})
		s.d.komunikat("Pauza druku z karty")
		s.pompa()
		return nil
	}
	return errors.New("nic nie jest drukowane")
}

func (s *sesja) wznow() error {
	if s.z != nil && s.z.tryb == trybUSB {
		if !s.z.pauzaHosta {
			return errors.New("druk nie jest wstrzymany")
		}
		s.z.pauzaHosta = false
		s.reczne = append([]string{"M602"}, s.reczne...)
		s.d.zm(func(st *Stan) {
			if st.Druk != nil {
				st.Druk.Stan = DrukDrukuje
			}
		})
		s.d.komunikat("Wznowienie")
		s.pompa()
		return nil
	}
	if s.sd != nil {
		if !s.sd.pauza {
			return errors.New("druk nie jest wstrzymany")
		}
		s.sd.pauza = false
		s.sd.ochronaDo = time.Now().Add(30 * time.Second)
		s.reczne = append([]string{"M602"}, s.reczne...)
		s.d.zm(func(st *Stan) {
			if st.Druk != nil {
				st.Druk.Stan = DrukDrukuje
			}
		})
		s.d.komunikat("Wznowienie druku z karty")
		s.pompa()
		return nil
	}
	return errors.New("nic nie jest drukowane")
}

func (s *sesja) anuluj() error {
	now := time.Now()
	if s.z != nil && s.z.tryb == trybUSB {
		if s.z.anulowanie {
			return errors.New("anulowanie już trwa")
		}
		s.z.anulowanie = true
		s.z.czasAnulowania = now
		s.reczne = append([]string{"M603"}, s.reczne...)
		s.d.zm(func(st *Stan) {
			if st.Druk != nil {
				st.Druk.Stan = DrukAnulowanie
			}
		})
		s.d.komunikat("Anulowanie druku")
		s.pompa()
		return nil
	}
	if s.z != nil && s.z.tryb == trybZapisSD {
		return s.przerwijZapis()
	}
	if s.sd != nil {
		if s.sd.anulowanie {
			return errors.New("anulowanie już trwa")
		}
		s.sd.anulowanie = true
		s.sd.ochronaDo = now.Add(30 * time.Second)
		s.reczne = append([]string{"M603"}, s.reczne...)
		s.d.zm(func(st *Stan) {
			if st.Druk != nil {
				st.Druk.Stan = DrukAnulowanie
			}
		})
		s.d.komunikat("Anulowanie druku z karty")
		s.pompa()
		return nil
	}
	return errors.New("nic nie jest drukowane")
}

func (s *sesja) przerwijZapis() error {
	if s.z == nil || s.z.tryb != trybZapisSD {
		return errors.New("nie trwa zapis na kartę")
	}
	if !s.z.m28Wyslane {
		s.koniecZapisu("przerwany", "Przerwano zapis na kartę")
		return nil
	}
	s.z.przerwij = true
	s.d.komunikat("Przerywam zapis na kartę…")
	s.pompa()
	return nil
}

func (s *sesja) restartDrukarki() {
	if s.z != nil {
		if s.z.tryb == trybUSB {
			s.koniecDruku(DrukBlad, "Drukarka zrestartowała się w trakcie druku")
		} else {
			s.koniecZapisu("blad", "Drukarka zrestartowała się w trakcie zapisu na kartę")
		}
	}
	if s.sd != nil {
		s.koniecSD(DrukBlad, "Drukarka zrestartowała się")
	}
	if s.gotowa {
		s.d.komunikat("Drukarka uruchomiła się ponownie")
		s.podgladPoWylaczeniu() // wyłączona i włączona szybciej, niż zauważyła cisza (reset przy otwarciu portu nie liczy się)
	}
	s.gotowa, s.czekaOk, s.resync, s.znanaLista, s.zbieramListe = false, false, false, false, false
	s.bezLotu()
	s.reczne = nil
	s.m110Proby = 0
	s.m110Kiedy = time.Now().Add(1500 * time.Millisecond)
	s.d.zm(func(st *Stan) { st.Polaczenie = PolCzeka; st.Firmware = ""; st.SDDrukuje = false })
}

func (s *sesja) bladDrukarki(l string) {
	m := strings.ToLower(l)
	if strings.Contains(m, "checksum") || strings.Contains(m, "line number") {
		if s.drenaz != nil {
			s.drenaz.cisza = time.Now()
		}
		return // błąd transmisji — za chwilę przyjdzie Resend
	}
	if strings.Contains(m, "writing to file") {
		// karta nie przyjęła linii (MSG_SD_ERR_WRITE_TO_FILE) — plik na karcie jest niepełny
		if z := s.z; z != nil && z.tryb == trybZapisSD {
			z.uszkodzony = true
		}
	}
	krytyczny := false
	for _, k := range []string{"halted", "kill", "stopped", "mintemp", "maxtemp", "thermal", "runaway", "heating failed"} {
		if strings.Contains(m, k) {
			krytyczny = true
		}
	}
	s.d.komunikat("Drukarka zgłasza: " + l)
	if !krytyczny {
		return
	}
	if s.z != nil {
		if s.z.tryb == trybUSB {
			s.koniecDruku(DrukBlad, l)
		} else {
			s.z.przerwij = true
		}
	}
	if s.sd != nil {
		s.d.zm(func(st *Stan) {
			if st.Druk != nil {
				st.Druk.Komunikat = l
			}
		})
	}
}

func (s *sesja) drukarkaMilczy() {
	if s.z != nil {
		if s.z.tryb == trybUSB {
			s.koniecDruku(DrukBlad, "Drukarka przestała odpowiadać (wyłączona?)")
		} else {
			s.koniecZapisu("blad", "Drukarka przestała odpowiadać")
		}
	}
	if s.sd != nil {
		s.koniecSD(DrukBlad, "Brak kontaktu z drukarką — stan druku z karty nieznany")
	}
	if s.gotowa {
		s.podgladPoWylaczeniu()
	}
	s.gotowa, s.czekaOk, s.resync, s.znanaLista = false, false, false, false
	s.bezLotu()
	s.reczne = nil
	s.ciszaProby = 0
	s.m110Proby = 3
	s.m110Kiedy = time.Now().Add(5 * time.Second)
	s.d.zm(func(st *Stan) {
		st.Polaczenie = PolCzeka
		st.Firmware = ""
		st.SDDrukuje = false
		st.Temp = Temperatury{}
	})
	s.d.komunikat("Drukarka nie odpowiada (wyłączona?)")
}

func (s *sesja) zegar() {
	now := time.Now()
	s.publikuj()
	if !s.gotowa {
		if !s.m110Kiedy.IsZero() && now.After(s.m110Kiedy) {
			s.wyslijM110()
			s.m110Proby++
			odstep := 3 * time.Second
			if s.m110Proby > 3 {
				odstep = 15 * time.Second
			}
			s.m110Kiedy = now.Add(odstep)
		}
		return
	}
	if s.drenaz != nil {
		s.sprawdzDrenaz()
		return
	}
	if z := s.z; z != nil && z.tryb == trybZapisSD && z.sprawdzanie && now.Sub(z.sprawdzOd) > 15*time.Second {
		s.sprawdzZapis(false)
	}
	if s.z != nil && s.z.tryb == trybUSB && s.z.anulowanie && now.Sub(s.z.czasAnulowania) > 10*time.Second {
		s.koniecDruku(DrukAnulowany, "Anulowano (drukarka nie potwierdziła M603 — wyłączam grzanie)")
		s.reczne = append(s.reczne, "M104 S0", "M140 S0", "M107", "M84")
	}
	cisza := time.Duration(s.d.cfg.CiszaS) * time.Second
	czekamy := cisza
	if z := s.z; z != nil && z.tryb == trybZapisSD && z.m28Ok && !z.m29Wyslane {
		// w zapisie na kartę drukarka nic nie wykonuje, każda linia to milisekundy (karta SD: do 0,5 s)
		czekamy = min(cisza, 2*time.Second)
	}
	if s.czekaOk {
		ref := s.wyslanoO
		if s.zyjeO.After(ref) {
			ref = s.zyjeO
		}
		if now.Sub(ref) > czekamy {
			// Zupełna cisza liczy się do „drukarka nie odpowiada”. Gdy przychodzą same temperatury,
			// drukarka żyje, tylko nie potwierdziła linii — ponawiamy ją bez końca (duplikat jest niegroźny).
			if now.Sub(s.odebranoO) > cisza {
				s.ciszaProby++
			}
			if s.ciszaProby > 2 {
				s.drukarkaMilczy()
				return
			}
			if len(s.lot) > 0 {
				// szybki zapis stanął (zgubione „ok” albo linia): jedna linia od najstarszej niepotwierdzonej —
				// już przyjętą drukarka odrzuci i poda, od której chce — potem znów kilka naraz
				n := s.lot[0].nr
				s.bezLotu()
				if z := s.z; z != nil && z.tryb == trybZapisSD {
					s.bladSzybkiego(fmt.Sprintf("Brak „ok” od %.1f s przy linii %d", now.Sub(ref).Seconds(), n))
				}
				s.jednaLinia = true
				s.czekaOk = false
				s.nastepny = n
				s.wyslanoO = now
				s.pompa()
				return
			}
			s.d.komunikat(fmt.Sprintf("Brak odpowiedzi drukarki od %d s — ponawiam linię %d", int(now.Sub(ref).Seconds()), s.wyslanoNr))
			s.czekaOk = false
			if s.wyslanoTresc == "M110" {
				s.resync = true
				s.resyncPo = now
			} else {
				s.nastepny = s.wyslanoNr
			}
			s.wyslanoO = now
			s.pompa()
		}
		return
	}
	if s.z == nil {
		okres := 5 * time.Second
		if s.sd != nil {
			okres = 3 * time.Second
		}
		if now.Sub(s.ostatniM27) > okres && len(s.reczne) == 0 {
			s.ostatniM27 = now
			s.reczne = append(s.reczne, "M27")
		}
		if s.sd != nil && now.Sub(s.ostatniM73) > 20*time.Second && len(s.reczne) <= 1 {
			s.ostatniM73 = now
			s.reczne = append(s.reczne, "M73")
		}
	} else if now.Sub(s.odebranoO) > 10*time.Second && len(s.reczne) == 0 && !s.wZapisieSD() {
		s.reczne = append(s.reczne, "M105") // sonda, gdy drukarka nic nie mówi (np. pauza bez autoraportu)
	}
	s.pompa()
}

func (s *sesja) publikuj() {
	z := s.z
	now := time.Now()
	s.d.zm(func(st *Stan) {
		if z != nil && z.tryb == trybUSB && st.Druk != nil {
			st.Druk.Linie = z.linie
			st.Druk.CzasS = int64(now.Sub(z.start).Seconds())
			if z.m73P >= 0 {
				st.Druk.Procent = float64(z.m73P)
			} else if z.meta.Linie > 0 {
				st.Druk.Procent = 100 * float64(z.linie) / float64(z.meta.Linie)
			}
			st.Druk.PozostaloMin = z.m73R
			st.Druk.PauzaDrukarki = z.pauzaDrukarki && !z.pauzaHosta
			bajt := z.bajty + int64(z.linie) // wysłane linie w postaci pliku na karcie (z CR LF)
			st.Druk.Bajt = &bajt
		}
		if z != nil && z.tryb == trybZapisSD && st.Zapis != nil {
			el := now.Sub(z.start).Seconds()
			st.Zapis.Linie = z.linie
			st.Zapis.CzasS = int64(el)
			st.Zapis.Szybki = z.szybko
			st.Zapis.Ponowienia = z.ponowienia
			if z.meta.Linie > 0 {
				st.Zapis.Procent = 100 * float64(z.linie) / float64(z.meta.Linie)
			}
			if el > 3 && z.linie > 0 {
				st.Zapis.LiniiNaS = float64(z.linie) / el
				st.Zapis.KBNaS = float64(z.bajty) / 1024 / el
				st.Zapis.PozostaloS = int64(float64(z.meta.Linie-int64(z.linie)) / st.Zapis.LiniiNaS)
			}
		}
		if s.sd != nil && st.Druk != nil && st.Druk.Zrodlo == "sd" {
			st.Druk.CzasS = int64(now.Sub(s.sd.start).Seconds())
		}
	})
}

func (s *sesja) koniecDruku(stan, kom string) {
	z := s.z
	if z == nil || z.tryb != trybUSB {
		return
	}
	s.publikuj()
	z.cz.Zamknij()
	s.d.mag.Zwolnij(z.nazwa)
	s.z = nil
	czas := time.Since(z.start)
	klucz := ""
	s.d.zm(func(st *Stan) {
		if st.Druk != nil {
			klucz = st.Druk.SDNazwa
			st.Druk.Stan = stan
			st.Druk.Komunikat = kom
			st.Druk.CzasS = int64(czas.Seconds())
			if stan == DrukKoniec {
				st.Druk.Procent = 100
				st.Druk.PozostaloMin = 0
				st.Druk.Bajt = st.Druk.Bajty
			}
		}
	})
	s.d.komunikat(fmt.Sprintf("%s: %s (czas %s, linii %d)", kom, z.nazwa, czas.Round(time.Second), z.linie))
	s.koniecPodgladu(klucz)
	if stan == DrukKoniec {
		s.usunZRoutera(z.nazwa, z.meta.Wgrany, "wydrukowany")
	}
}

// koniecPodgladu — druk się skończył (jakkolwiek): kopia do podglądu nie jest już potrzebna.
func (s *sesja) koniecPodgladu(klucz string) {
	if klucz != "" && s.d.kopie.Usun(klucz) {
		s.d.konsola("! Kopia do podglądu " + klucz + " usunięta z routera (koniec druku)")
	}
}

// podgladPoWylaczeniu — drukarka wyłączona albo zrestartowana: kopie do podglądu znikają z routera.
func (s *sesja) podgladPoWylaczeniu() {
	if n := s.d.kopie.UsunWszystkie(); n > 0 {
		s.d.konsola("! Kopia do podglądu usunięta z routera (drukarka wyłączona)")
	}
}

// kopiaZRoutera — plik z routera, który już leży na karcie (te same polecenia, ta sama długość), a nie ma jeszcze
// kopii do podglądu (wysłany ponownie, druk przez USB): kopia powstaje, zanim plik zniknie z routera.
func (s *sesja) kopiaZRoutera(nazwa string, m MetaPliku) {
	rozmiar := m.BajtyBezKom + m.Linie
	if !s.naKarcie(m) || s.d.kopie.JestLubBedzie(m.SDNazwa, rozmiar) {
		return
	}
	if teraz, err := s.d.mag.Meta(nazwa); err != nil || teraz.Wgrany != m.Wgrany {
		return // w międzyczasie wgrano inny plik o tej nazwie
	}
	w, _ := s.d.mag.KartaPoNazwieSD(m.SDNazwa)
	s.d.kopie.Zachowaj(s.d.mag.plikGz(nazwa), MetaKopii{Nazwa: m.SDNazwa, Rozmiar: rozmiar, Kiedy: w.Kiedy, Opis: w.Nazwa})
}

// nazwa83 — nazwa 8.3 pliku z karty, który podała drukarka (M27 podaje długą nazwę, jeśli plik ją ma).
func (s *sesja) nazwa83(n string) string {
	n = strings.TrimPrefix(strings.TrimSpace(n), "/")
	if n == "" {
		return ""
	}
	for _, p := range s.listaSD {
		if strings.EqualFold(p.Nazwa, n) || (p.Dluga != "" && strings.EqualFold(p.Dluga, n)) {
			return p.Nazwa
		}
	}
	if i := strings.LastIndexByte(n, '.'); len(n) <= 12 && i > 0 && i <= 8 && len(n)-i <= 4 && !strings.ContainsAny(n, " /") {
		return strings.ToUpper(n)
	}
	return ""
}

// usunZRoutera zwalnia pamięć routera z pliku, który nie jest już potrzebny
// (o ile w międzyczasie nie wgrano nowego pliku o tej samej nazwie).
func (s *sesja) usunZRoutera(nazwa string, wgrany int64, powod string) {
	m, err := s.d.mag.Meta(nazwa)
	if err != nil || m.Wgrany != wgrany {
		return
	}
	if s.d.mag.Usun(nazwa) == nil {
		s.d.konsola("! Usunięto z pamięci routera (" + powod + "): " + nazwa)
	}
}

func (s *sesja) koniecZapisu(stan, kom string) {
	z := s.z
	if z == nil || z.tryb != trybZapisSD {
		return
	}
	s.publikuj()
	z.cz.Zamknij()
	s.d.mag.Zwolnij(z.nazwa)
	s.z = nil
	s.bezLotu()
	s.d.zm(func(st *Stan) {
		if st.Zapis != nil {
			st.Zapis.Stan = stan
			st.Zapis.Komunikat = kom
			if stan == "gotowe" {
				st.Zapis.Procent = 100
				st.Zapis.PozostaloS = 0
			}
		}
	})
	s.d.komunikat(kom)
}

func (s *sesja) koniecSD(stan, kom string) {
	if s.sd == nil {
		return
	}
	s.publikuj()
	klucz := strings.ToUpper(s.sd.nazwa)
	defer func() { s.koniecPodgladu(klucz) }()
	s.sd = nil
	s.d.zm(func(st *Stan) {
		st.SDDrukuje = false
		if st.Druk != nil && st.Druk.Zrodlo == "sd" {
			if st.Druk.SDNazwa != "" {
				klucz = st.Druk.SDNazwa
			}
			st.Druk.Stan = stan
			st.Druk.Komunikat = kom
			if stan == DrukKoniec {
				st.Druk.Procent = 100
				st.Druk.PozostaloMin = 0
				st.Druk.Bajt = st.Druk.Bajty
			}
		}
	})
	s.d.komunikat(kom)
}

func (s *sesja) sprzatnij() {
	if s.z != nil {
		if s.z.tryb == trybUSB {
			s.koniecDruku(DrukBlad, "Przerwane — utracono połączenie z drukarką")
		} else {
			s.koniecZapisu("blad", "Przerwane — utracono połączenie z drukarką")
		}
	}
	if s.sd != nil {
		s.d.zm(func(st *Stan) {
			if st.Druk != nil && st.Druk.Zrodlo == "sd" {
				st.Druk.Komunikat = "Brak połączenia z drukarką — druk z karty trwa dalej na drukarce"
			}
		})
	}
}

func (s *sesja) wykonaj(k komenda) error {
	switch k.rodzaj {
	case "polacz":
		return nil
	case "drukuj", "na-karte", "na-karte-drukuj":
		return s.zlec(zlecenie{nazwa: k.arg, tryb: k.rodzaj})
	case "sd-drukuj":
		if !s.gotowa {
			return errors.New("drukarka nie odpowiada")
		}
		if s.z != nil || s.sd != nil {
			return errors.New("drukarka jest zajęta")
		}
		s.startSD(k.arg, s.opisSD(k.arg))
		s.pompa()
		return nil
	case "sd-usun":
		if !s.gotowa {
			return errors.New("drukarka nie odpowiada")
		}
		if s.sd != nil {
			// M30 zamyka otwarty plik karty (Marlin_main.cpp) — usunięcie czegokolwiek przerwałoby druk z karty
			return errors.New("trwa druk z karty — usuwanie plików po jego końcu")
		}
		if s.z != nil && s.z.tryb == trybZapisSD {
			return errors.New("trwa zapis na kartę")
		}
		s.reczne = append(s.reczne, "M30 "+k.arg, poleceniaListy)
		s.d.mag.ZapomnijKarte(k.arg)
		s.d.kopie.Usun(k.arg)
		s.pompa()
		return nil
	case "sd-lista":
		if !s.gotowa {
			return errors.New("drukarka nie odpowiada")
		}
		if !s.wZapisieSD() {
			s.reczne = append(s.reczne, poleceniaListy)
			s.pompa()
		}
		return nil
	case "pauza":
		return s.pauza()
	case "wznow":
		return s.wznow()
	case "anuluj":
		return s.anuluj()
	case "gcode":
		if !s.gotowa {
			return errors.New("drukarka nie odpowiada")
		}
		if s.z != nil && s.z.tryb == trybZapisSD {
			return errors.New("trwa zapis na kartę — polecenia dopiero po zapisie")
		}
		for _, l := range strings.Split(k.arg, "\n") {
			if i := strings.IndexByte(l, ';'); i >= 0 {
				l = l[:i]
			}
			l = strings.TrimSpace(l)
			if l == "" {
				continue
			}
			if f := strings.SplitN(l, " ", 2); len(f) == 2 {
				l = strings.ToUpper(f[0]) + " " + f[1]
			} else {
				l = strings.ToUpper(l)
			}
			s.reczne = append(s.reczne, l)
		}
		s.pompa()
		return nil
	case "surowa":
		if s.z != nil && s.z.tryb == trybZapisSD {
			return errors.New("trwa zapis na kartę — polecenia dopiero po zapisie")
		}
		s.pisz(k.arg)
		s.d.konsola("> " + k.arg)
		return nil
	}
	return errors.New("nieznane polecenie")
}
