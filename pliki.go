package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/crc64"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

var (
	ErrPamiec     = errors.New("za mało wolnej pamięci w routerze na ten plik")
	ErrLimit      = errors.New("plik za duży dla pamięci routera")
	ErrBinarny    = errors.New("to binarny G-code (.bgcode), MK3S go nie obsługuje — w PrusaSlicerze wyłącz „Binarny G-code” w ustawieniach drukarki")
	ErrBrakPliku  = errors.New("nie ma takiego pliku na routerze")
	ErrPlikZajety = errors.New("ten plik jest właśnie używany (druk albo zapis na kartę)")
)

// MetaPliku — opis pliku G-code trzymanego w routerze.
type MetaPliku struct {
	Nazwa       string `json:"nazwa"`
	Rozmiar     int64  `json:"rozmiar"`       // bajty oryginału
	Gz          int64  `json:"gz"`            // bajty po kompresji (w RAM routera)
	Linie       int64  `json:"linie"`         // linie z poleceniami (bez komentarzy)
	BajtyBezKom int64  `json:"bajty_bez_kom"` // to, co faktycznie idzie do drukarki
	Wgrany      int64  `json:"wgrany"`
	SzacCzas    string `json:"szac_czas,omitempty"`
	FilamentG   string `json:"filament_g,omitempty"`
	Typ         string `json:"typ,omitempty"`
	Model       string `json:"model,omitempty"`
	SDNazwa     string `json:"sd_nazwa,omitempty"` // nazwa 8.3 na karcie, jeśli skopiowany
	Skrot       string `json:"skrot,omitempty"`    // CRC-64 samych poleceń (bez komentarzy)
}

// Magazyn — pliki G-code w katalogu (na routerze w RAM), skompresowane gzipem.
type Magazyn struct {
	kat      string
	limit    int64
	minWolny int64
	mu       sync.Mutex
	uzywane  map[string]int
	muKarty  sync.Mutex
	idxKarty string // plik indeksu karty; pusty = <katalog>/karta.idx
	kopie    *Kopie // kopie plików z karty (do podglądu): ustępują miejsca wgrywanym plikom
}

// WpisKarty — plik skopiowany przez program na kartę. Zostaje po usunięciu pliku z routera,
// żeby lista karty znała oryginalną nazwę, a ponowne wysłanie tego samego pliku nie kopiowało go drugi raz.
type WpisKarty struct {
	SDNazwa string `json:"sd_nazwa"`
	Nazwa   string `json:"nazwa"`
	Skrot   string `json:"skrot"`
	Bajty   int64  `json:"bajty"` // długość pliku na karcie (każda linia z CR LF)
	Kiedy   int64  `json:"kiedy"`
}

func (m *Magazyn) plikKarty() string {
	if m.idxKarty != "" {
		return m.idxKarty
	}
	return filepath.Join(m.kat, "karta.idx")
}

func (m *Magazyn) wpisyKarty() []WpisKarty {
	var w []WpisKarty
	if b, err := os.ReadFile(m.plikKarty()); err == nil {
		json.Unmarshal(b, &w)
	}
	return w
}

// ZapamietajKarte dopisuje plik skopiowany na kartę (zastępuje wpisy o tej samej nazwie na karcie).
func (m *Magazyn) ZapamietajKarte(n WpisKarty) {
	m.muKarty.Lock()
	defer m.muKarty.Unlock()
	nowe := []WpisKarty{n}
	for _, w := range m.wpisyKarty() {
		if !strings.EqualFold(w.SDNazwa, n.SDNazwa) && len(nowe) < 100 {
			nowe = append(nowe, w)
		}
	}
	b, _ := json.Marshal(nowe)
	tmp := m.plikKarty() + ".part"
	if os.WriteFile(tmp, b, 0644) == nil {
		os.Rename(tmp, m.plikKarty())
	}
}

// ZapomnijKarte usuwa z indeksu plik skasowany z karty (inaczej „Drukuj” z PrusaSlicera wybrałby nieistniejący plik).
func (m *Magazyn) ZapomnijKarte(sd string) {
	m.muKarty.Lock()
	defer m.muKarty.Unlock()
	stare := m.wpisyKarty()
	var nowe []WpisKarty
	for _, w := range stare {
		if !strings.EqualFold(w.SDNazwa, sd) {
			nowe = append(nowe, w)
		}
	}
	if len(nowe) == len(stare) {
		return
	}
	b, _ := json.Marshal(nowe)
	tmp := m.plikKarty() + ".part"
	if os.WriteFile(tmp, b, 0644) == nil {
		os.Rename(tmp, m.plikKarty())
	}
}

func (m *Magazyn) KartaPoSkrocie(skrot string) (WpisKarty, bool) {
	m.muKarty.Lock()
	defer m.muKarty.Unlock()
	for _, w := range m.wpisyKarty() {
		if skrot != "" && w.Skrot == skrot {
			return w, true
		}
	}
	return WpisKarty{}, false
}

func (m *Magazyn) KartaPoNazwieSD(sd string) (WpisKarty, bool) {
	m.muKarty.Lock()
	defer m.muKarty.Unlock()
	for _, w := range m.wpisyKarty() {
		if strings.EqualFold(w.SDNazwa, sd) {
			return w, true
		}
	}
	return WpisKarty{}, false
}

func nowyMagazyn(kat string, limitMB, minWolnyMB int, idxKarty string) (*Magazyn, error) {
	if err := os.MkdirAll(kat, 0755); err != nil {
		return nil, err
	}
	stare, _ := filepath.Glob(filepath.Join(kat, "*.part"))
	for _, p := range stare {
		os.Remove(p)
	}
	return &Magazyn{kat: kat, limit: int64(limitMB) << 20, minWolny: int64(minWolnyMB) << 20, uzywane: map[string]int{}, idxKarty: idxKarty}, nil
}

func (m *Magazyn) plikGz(nazwa string) string   { return filepath.Join(m.kat, nazwa+".gz") }
func (m *Magazyn) plikMeta(nazwa string) string { return filepath.Join(m.kat, nazwa+".json") }

// czystaNazwa — bezpieczna nazwa pliku (bez katalogów i dziwnych znaków).
func czystaNazwa(n string) string {
	n = strings.ReplaceAll(n, "\\", "/")
	n = filepath.Base("/" + n)
	ext := strings.ToLower(filepath.Ext(n))
	if ext != ".gcode" && ext != ".gco" && ext != ".g" {
		ext = ".gcode"
	} else {
		n = n[:len(n)-len(ext)]
	}
	var b strings.Builder
	ile := 0
	for _, r := range n {
		if ile >= 100 {
			break
		}
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-_+()", r):
			b.WriteRune(r)
		case r == '.':
			b.WriteRune('.')
		default:
			b.WriteRune('_')
		}
		ile++
	}
	s := strings.Trim(b.String(), "._")
	if s == "" {
		s = "plik"
	}
	return s + ext
}

// wolnyRAM — MemAvailable z /proc/meminfo; -1 gdy nieznane (np. Windows w testach).
func wolnyRAM() int64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return -1
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "MemAvailable:") {
			f := strings.Fields(l)
			if len(f) >= 2 {
				kb, err := strconv.ParseInt(f[1], 10, 64)
				if err == nil {
					return kb << 10
				}
			}
		}
	}
	return -1
}

func (m *Magazyn) Lista() []MetaPliku {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lista()
}

func (m *Magazyn) lista() []MetaPliku {
	pliki, _ := filepath.Glob(filepath.Join(m.kat, "*.json"))
	var out []MetaPliku
	for _, p := range pliki {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var mp MetaPliku
		if json.Unmarshal(b, &mp) == nil && mp.Nazwa != "" {
			out = append(out, mp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Wgrany > out[j].Wgrany })
	return out
}

func (m *Magazyn) RazemGz() int64 {
	var s int64
	for _, mp := range m.Lista() {
		s += mp.Gz
	}
	return s
}

func (m *Magazyn) Meta(nazwa string) (MetaPliku, error) {
	b, err := os.ReadFile(m.plikMeta(nazwa))
	if err != nil {
		return MetaPliku{}, ErrBrakPliku
	}
	var mp MetaPliku
	err = json.Unmarshal(b, &mp)
	return mp, err
}

func (m *Magazyn) ZapiszMeta(mp MetaPliku) error {
	b, _ := json.Marshal(mp)
	tmp := m.plikMeta(mp.Nazwa) + ".part"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, m.plikMeta(mp.Nazwa))
}

func (m *Magazyn) Usun(nazwa string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uzywane[nazwa] > 0 {
		return ErrPlikZajety
	}
	if _, err := os.Stat(m.plikMeta(nazwa)); err != nil {
		return ErrBrakPliku
	}
	os.Remove(m.plikGz(nazwa))
	return os.Remove(m.plikMeta(nazwa))
}

func (m *Magazyn) Uzyj(nazwa string) {
	m.mu.Lock()
	m.uzywane[nazwa]++
	m.mu.Unlock()
}

func (m *Magazyn) Zwolnij(nazwa string) {
	m.mu.Lock()
	if m.uzywane[nazwa] > 0 {
		m.uzywane[nazwa]--
	}
	m.mu.Unlock()
}

// zrobMiejsce usuwa najstarsze nieużywane pliki, aż zmieści się `potrzeba` bajtów.
func (m *Magazyn) zrobMiejsce(potrzeba int64, pomin string) {
	l := m.lista()
	var suma int64
	for _, mp := range l {
		suma += mp.Gz
	}
	for i := len(l) - 1; i >= 0 && suma+potrzeba > m.limit; i-- {
		mp := l[i]
		if mp.Nazwa == pomin || m.uzywane[mp.Nazwa] > 0 {
			continue
		}
		os.Remove(m.plikGz(mp.Nazwa))
		os.Remove(m.plikMeta(mp.Nazwa))
		suma -= mp.Gz
	}
}

// Zapisz przyjmuje plik G-code ze strumienia i zapisuje go skompresowanego.
// dlugosc — przybliżony rozmiar (Content-Length), 0 gdy nieznany.
func (m *Magazyn) Zapisz(nazwa string, r io.Reader, dlugosc int64) (MetaPliku, error) {
	nazwa = czystaNazwa(nazwa)
	oczekiwane := dlugosc / 4
	if dlugosc <= 0 {
		oczekiwane = 4 << 20
	}
	if w := wolnyRAM(); w >= 0 && w-oczekiwane < m.minWolny {
		// wgrywany plik ma pierwszeństwo: najpierw usuwamy kopie do podglądu
		m.kopie.ZwolnijRAM(m.minWolny + oczekiwane)
		if w := wolnyRAM(); w >= 0 && w-oczekiwane < m.minWolny {
			return MetaPliku{}, ErrPamiec
		}
	}
	if oczekiwane > m.limit {
		return MetaPliku{}, ErrLimit
	}
	m.mu.Lock()
	if m.uzywane[nazwa] > 0 {
		m.mu.Unlock()
		return MetaPliku{}, ErrPlikZajety
	}
	m.uzywane[nazwa]++ // nikt nie ruszy pliku w trakcie zapisu
	m.zrobMiejsce(oczekiwane, nazwa)
	m.mu.Unlock()
	defer m.Zwolnij(nazwa)

	tmp := m.plikGz(nazwa) + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return MetaPliku{}, err
	}
	porazka := func(e error) (MetaPliku, error) {
		f.Close()
		os.Remove(tmp)
		return MetaPliku{}, e
	}
	gw, _ := gzip.NewWriterLevel(f, gzip.BestSpeed)
	mp := MetaPliku{Nazwa: nazwa, Wgrany: time.Now().Unix()}
	sk := &skaner{m: &mp, h: crc64.New(crc64.MakeTable(crc64.ECMA))}
	buf := make([]byte, 32<<10)
	var razem, kontrola int64
	pierwszy := true
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if pierwszy && n >= 4 {
				if bytes.HasPrefix(buf[:n], []byte("GCDE")) {
					return porazka(ErrBinarny)
				}
				pierwszy = false
			}
			if _, err := gw.Write(buf[:n]); err != nil {
				return porazka(err)
			}
			sk.Write(buf[:n])
			razem += int64(n)
			if razem-kontrola >= 1<<20 {
				kontrola = razem
				if w := wolnyRAM(); w >= 0 && w < m.minWolny {
					m.kopie.ZwolnijRAM(m.minWolny)
					if w := wolnyRAM(); w >= 0 && w < m.minWolny/2 {
						return porazka(ErrPamiec)
					}
				}
				if st, err := f.Stat(); err == nil && st.Size() > m.limit {
					return porazka(ErrLimit)
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return porazka(rerr)
		}
	}
	sk.Zamknij()
	if err := gw.Close(); err != nil {
		return porazka(err)
	}
	st, err := f.Stat()
	if err != nil {
		return porazka(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return MetaPliku{}, err
	}
	if mp.Linie == 0 {
		os.Remove(tmp)
		return MetaPliku{}, errors.New("plik nie zawiera poleceń G-code")
	}
	mp.Rozmiar = razem
	mp.Gz = st.Size()
	mp.Skrot = fmt.Sprintf("%016x", sk.h.Sum64())
	// Te same polecenia co w pliku już skopiowanym na kartę (np. ponowny eksport z PrusaSlicera,
	// różni się tylko komentarzami) — zapamiętaj nazwę na karcie, żeby nie kopiować drugi raz.
	if w, ok := m.KartaPoSkrocie(mp.Skrot); ok {
		mp.SDNazwa = w.SDNazwa
	}
	if err := os.Rename(tmp, m.plikGz(nazwa)); err != nil {
		os.Remove(tmp)
		return MetaPliku{}, err
	}
	if err := m.ZapiszMeta(mp); err != nil {
		return MetaPliku{}, err
	}
	return mp, nil
}

// skaner liczy linie poleceń i wyciąga dane z komentarzy PrusaSlicera.
type skaner struct {
	m      *MetaPliku
	reszta []byte
	pomin  bool
	h      hash.Hash64
}

func (s *skaner) Write(p []byte) {
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			if !s.pomin && len(s.reszta)+len(p) <= 4096 {
				s.reszta = append(s.reszta, p...)
			} else {
				s.reszta = s.reszta[:0]
				s.pomin = true
			}
			return
		}
		if !s.pomin {
			if len(s.reszta) > 0 {
				s.reszta = append(s.reszta, p[:i]...)
				s.linia(s.reszta)
			} else {
				s.linia(p[:i])
			}
		}
		s.reszta = s.reszta[:0]
		s.pomin = false
		p = p[i+1:]
	}
}

func (s *skaner) Zamknij() {
	if len(s.reszta) > 0 && !s.pomin {
		s.linia(s.reszta)
	}
	s.reszta = nil
}

var metaKlucze = []struct {
	pref string
	pole func(m *MetaPliku) *string
}{
	{"; estimated printing time (normal mode) = ", func(m *MetaPliku) *string { return &m.SzacCzas }},
	{"; filament used [g] = ", func(m *MetaPliku) *string { return &m.FilamentG }},
	{"; filament_type = ", func(m *MetaPliku) *string { return &m.Typ }},
	{"; printer_model = ", func(m *MetaPliku) *string { return &m.Model }},
}

func (s *skaner) linia(l []byte) {
	l = bytes.TrimRight(l, "\r")
	if len(l) > 0 && l[0] == ';' {
		for _, k := range metaKlucze {
			if bytes.HasPrefix(l, []byte(k.pref)) {
				*k.pole(s.m) = strings.TrimSpace(string(l[len(k.pref):]))
			}
		}
		return
	}
	if i := bytes.IndexByte(l, ';'); i >= 0 {
		l = l[:i]
	}
	l = bytes.TrimSpace(l)
	if len(l) > 0 {
		s.m.Linie++
		s.m.BajtyBezKom += int64(len(l)) + 1
		s.h.Write(l)
		s.h.Write([]byte{'\n'})
	}
}

// Czytnik — odczyt pliku linia po linii (już bez komentarzy) do wysłania drukarce.
type Czytnik struct {
	f    *os.File
	gz   *gzip.Reader
	br   *bufio.Reader
	licz *licznik
}

type licznik struct {
	r io.Reader
	n int64
}

func (l *licznik) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.n += int64(n)
	return n, err
}

func (m *Magazyn) Otworz(nazwa string) (*Czytnik, MetaPliku, error) {
	mp, err := m.Meta(nazwa)
	if err != nil {
		return nil, mp, err
	}
	f, err := os.Open(m.plikGz(nazwa))
	if err != nil {
		return nil, mp, ErrBrakPliku
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		return nil, mp, err
	}
	l := &licznik{r: gz}
	return &Czytnik{f: f, gz: gz, br: bufio.NewReaderSize(l, 16<<10), licz: l}, mp, nil
}

// polecenie — linia pliku tak, jak idzie do drukarki: bez komentarza i bez białych znaków z brzegów ("" = nic).
func polecenie(l string) string {
	if i := strings.IndexByte(l, ';'); i >= 0 {
		l = l[:i]
	}
	return strings.TrimSpace(l)
}

// pominietaNaKarcie — linii z „M28” albo „M29” nie zapisujemy na kartę: drukarka w trakcie zapisu kończy plik
// na każdej linii zawierającej „M29”.
func pominietaNaKarcie(l string) bool {
	return strings.HasPrefix(l, "M28") || strings.Contains(l, "M29")
}

// Linia zwraca kolejne polecenie (bez komentarza); ok=false na końcu pliku.
func (c *Czytnik) Linia() (string, bool, error) {
	for {
		l, err := c.br.ReadString('\n')
		if len(l) > 0 {
			l = polecenie(l)
			if l != "" {
				return l, true, nil
			}
		}
		if err == io.EOF {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
	}
}

func (c *Czytnik) Bajty() int64 { return c.licz.n - int64(c.br.Buffered()) }

func (c *Czytnik) Zamknij() {
	if c == nil {
		return
	}
	c.gz.Close()
	c.f.Close()
}
