package main

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// Kopie (1.3) — kopie plików skopiowanych na kartę SD, do podglądu G-code na panelu: drukarka przez USB nie oddaje
// treści plików z karty. Kopia ma dokładnie te bajty, które są na karcie (polecenia bez komentarzy, każda linia
// z CR LF), więc pozycja z M27 („SD printing byte X/Y”) wskazuje to samo miejsce w kopii. Klucz kopii to nazwa 8.3
// na karcie. Kopie leżą skompresowane w RAM routera (<katalog>/kopie) i znikają po jego restarcie. Wgrywane pliki
// mają pierwszeństwo: przy braku pamięci najpierw idą kopie.
//
// Kopia jest tylko do podglądu bieżącego wydruku, więc router trzyma jedną: ostatnio wysłanego pliku (i drukowanego,
// jeśli to inny). Znika po zakończeniu jego druku, po wysłaniu następnego pliku, po usunięciu pliku z karty
// i po wyłączeniu drukarki (sesja woła Usun / UsunWszystkie).
type Kopie struct {
	kat      string
	limit    int64
	minWolny int64 // wolny RAM, którego kopie nie zajmą (próg wgrywania plików + zapas)

	chron  func() string // nazwa 8.3 drukowanego pliku — jego kopii nie usuwamy
	zajety func() bool   // trwa zapis na kartę albo druk przez USB — kopie pracują wolniej
	log    func(string)

	mu    sync.Mutex
	wpisy map[string]*MetaKopii // klucz: nazwa 8.3 wielkimi literami
	wToku map[string]int64      // kopie w kolejce: klucz → rozmiar
	gen   map[string]int64      // ostatnie zlecenie albo usunięcie danej nazwy (starsze zlecenia przepadają)
	licz  int64
	zlec  chan zadanieKopii
}

type MetaKopii struct {
	Nazwa    string `json:"nazwa"`   // nazwa 8.3 na karcie
	Rozmiar  int64  `json:"rozmiar"` // bajty na karcie (= po rozpakowaniu kopii)
	Gz       int64  `json:"gz"`
	Kiedy    int64  `json:"kiedy"` // jak sd_pliki[].kiedy (indeks karty)
	Opis     string `json:"opis,omitempty"`
	Zrobiona int64  `json:"zrobiona"`
	// Kolejnosc rośnie z każdą kopią i nie zależy od zegara (dwie kopie w tej samej sekundzie, zmiana czasu po NTP):
	// po niej wybierana jest najstarsza do usunięcia.
	Kolejnosc int64 `json:"kolejnosc"`
}

type zadanieKopii struct {
	zrodlo string // plik .gz z routera (twarde dowiązanie albo kopia) — usuwany po przetworzeniu
	meta   MetaKopii
	gen    int64
}

// zapasKopii — tyle wolnego RAM ponad próg wgrywania plików zostawiają kopie.
const zapasKopii = 4 << 20

func nowaKopie(kat string, limit, minWolnyPlikow int64) (*Kopie, error) {
	if err := os.MkdirAll(kat, 0755); err != nil {
		return nil, err
	}
	k := &Kopie{kat: kat, limit: limit, minWolny: minWolnyPlikow + zapasKopii, wpisy: map[string]*MetaKopii{},
		wToku: map[string]int64{}, gen: map[string]int64{}, zlec: make(chan zadanieKopii, 16),
		chron: func() string { return "" }, zajety: func() bool { return false }, log: func(string) {}}
	if limit <= 0 { // kopie wyłączone (limit_kopii_mb 0): znikają też te sprzed restartu programu
		os.RemoveAll(kat)
		return k, nil
	}
	smieci, _ := filepath.Glob(filepath.Join(kat, "*.part"))
	zrodla, _ := filepath.Glob(filepath.Join(kat, "*.zrodlo"))
	for _, p := range append(smieci, zrodla...) {
		os.Remove(p)
	}
	// kopie sprzed restartu programu (restart routera czyści /tmp)
	meta, _ := filepath.Glob(filepath.Join(kat, "*.json"))
	for _, p := range meta {
		var m MetaKopii
		b, err := os.ReadFile(p)
		if err == nil {
			err = json.Unmarshal(b, &m)
		}
		klucz, ok := kluczKopii(m.Nazwa)
		var st os.FileInfo
		if err == nil && ok {
			st, err = os.Stat(filepath.Join(kat, klucz+".gz"))
		}
		if err != nil || !ok || filepath.Base(p) != klucz+".json" {
			os.Remove(p)
			continue
		}
		m.Gz = st.Size()
		k.wpisy[klucz] = &m
		k.licz = max(k.licz, m.Kolejnosc)
	}
	return k, nil
}

// Uruchom podłącza kopie do drukarki i startuje pracę w tle.
func (k *Kopie) Uruchom(chron func() string, zajety func() bool, log func(string)) {
	if k == nil {
		return
	}
	k.chron, k.zajety, k.log = chron, zajety, log
	go k.pracuj()
}

// kluczKopii — nazwa 8.3 wielkimi literami, o ile nadaje się na nazwę pliku (bez katalogów i dziwnych znaków).
func kluczKopii(n string) (string, bool) {
	n = strings.ToUpper(strings.TrimPrefix(strings.TrimSpace(n), "/"))
	if n == "" || len(n) > 64 || n[0] == '.' || strings.Contains(n, "..") {
		return "", false
	}
	for _, r := range n {
		if !((r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("._-~", r)) {
			return "", false
		}
	}
	return n, true
}

func (k *Kopie) sciezka(klucz, rozsz string) string { return filepath.Join(k.kat, klucz+rozsz) }

// Zachowaj zleca zrobienie kopii z pliku routera (plik .gz z Magazynu). Wywoływane z pętli drukarki, więc tylko
// dowiązuje plik (twarde dowiązanie: plik może zaraz zniknąć z routera) i wraca; reszta dzieje się w tle.
// meta.Rozmiar — długość pliku na karcie: kopia o innej długości przepada.
func (k *Kopie) Zachowaj(plikGz string, meta MetaKopii) {
	if k == nil || k.limit <= 0 {
		return
	}
	klucz, ok := kluczKopii(meta.Nazwa)
	if !ok {
		return
	}
	meta.Nazwa = klucz
	chron := k.chron() // przed k.mu (kolejność blokad: kopie → drukarka)
	k.mu.Lock()
	for _, kl := range k.klucze() { // zostaje jedna kopia: tego pliku (i drukowanego, jeśli to inny)
		if kl != klucz && !strings.EqualFold(kl, chron) {
			k.usunPod(kl)
		}
	}
	k.licz++
	gen := k.licz
	k.gen[klucz] = gen
	k.wToku[klucz] = meta.Rozmiar
	zrodlo := k.sciezka(fmt.Sprintf("%s.%d", klucz, gen), ".zrodlo")
	k.mu.Unlock()
	porzuc := func(powod string) {
		os.Remove(zrodlo)
		k.mu.Lock()
		if k.gen[klucz] == gen {
			delete(k.wToku, klucz)
		}
		k.mu.Unlock()
		k.log("Kopia do podglądu " + klucz + " " + powod)
	}
	if err := os.Link(plikGz, zrodlo); err != nil {
		if err := kopiujPlik(plikGz, zrodlo); err != nil {
			porzuc("nie powstała: " + err.Error())
			return
		}
	}
	select {
	case k.zlec <- zadanieKopii{zrodlo: zrodlo, meta: meta, gen: gen}:
	default:
		porzuc("pominięta: za dużo kopii naraz")
	}
}

func kopiujPlik(z, do string) error {
	f, err := os.Open(z)
	if err != nil {
		return err
	}
	defer f.Close()
	g, err := os.Create(do)
	if err != nil {
		return err
	}
	if _, err := io.Copy(g, f); err != nil {
		g.Close()
		return err
	}
	return g.Close()
}

func (k *Kopie) pracuj() {
	for z := range k.zlec {
		k.zrob(z)
		k.mu.Lock()
		if k.gen[z.meta.Nazwa] == z.gen {
			delete(k.wToku, z.meta.Nazwa)
		}
		k.mu.Unlock()
	}
}

// zrob — rozpakowuje plik z routera i zapisuje kopię: te same linie i w tej samej postaci, co przy zapisie na kartę.
func (k *Kopie) zrob(z zadanieKopii) {
	defer os.Remove(z.zrodlo)
	m := z.meta
	part := k.sciezka(fmt.Sprintf("%s.%d", m.Nazwa, z.gen), ".part")
	n, gz, err := k.przetworz(z.zrodlo, part)
	if err == nil && n != m.Rozmiar {
		err = fmt.Errorf("długość %d B zamiast %d B jak na karcie", n, m.Rozmiar)
	}
	if err != nil {
		os.Remove(part)
		k.log("Kopia do podglądu " + m.Nazwa + " nie powstała: " + err.Error())
		return
	}
	m.Gz = gz
	m.Zrobiona = time.Now().Unix()
	chron := k.chron()
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.gen[m.Nazwa] != z.gen {
		os.Remove(part) // w międzyczasie plik usunięto z karty albo zlecono nowszą kopię
		return
	}
	if !k.miejsce(gz, m.Nazwa, chron) {
		os.Remove(part)
		kom := fmt.Sprintf("Kopia do podglądu %s pominięta: brak miejsca (%d kB po kompresji)", m.Nazwa, gz>>10)
		go k.log(kom) // poza blokadą kopii
		return
	}
	k.licz++
	m.Kolejnosc = k.licz
	b, _ := json.Marshal(m)
	tmp := k.sciezka(m.Nazwa, ".json.part")
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		os.Remove(part)
		return
	}
	if err := os.Rename(part, k.sciezka(m.Nazwa, ".gz")); err != nil {
		os.Remove(part)
		os.Remove(tmp)
		return
	}
	os.Rename(tmp, k.sciezka(m.Nazwa, ".json"))
	k.wpisy[m.Nazwa] = &m
}

// przetworz zapisuje do `do` (gzip) polecenia pliku `z` tak, jak trafiają na kartę; zwraca długość po rozpakowaniu.
func (k *Kopie) przetworz(z, do string) (int64, int64, error) {
	f, err := os.Open(z)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return 0, 0, err
	}
	defer gr.Close()
	g, err := os.Create(do)
	if err != nil {
		return 0, 0, err
	}
	gw, _ := gzip.NewWriterLevel(g, gzip.BestSpeed)
	bw := bufio.NewWriterSize(gw, 32<<10)
	br := bufio.NewReaderSize(gr, 32<<10)
	var n, porcja int64
	for {
		l, rerr := br.ReadString('\n')
		if l = polecenie(l); l != "" && !pominietaNaKarcie(l) {
			bw.WriteString(l)
			bw.WriteString("\r\n")
			n += int64(len(l)) + 2
			porcja += int64(len(l)) + 2
			if porcja >= 64<<10 {
				porcja = 0
				if k.zajety() {
					time.Sleep(15 * time.Millisecond) // zapis na kartę i druk przez USB mają pierwszeństwo
				} else {
					runtime.Gosched()
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			g.Close()
			return 0, 0, rerr
		}
	}
	if err := bw.Flush(); err != nil {
		g.Close()
		return 0, 0, err
	}
	if err := gw.Close(); err != nil {
		g.Close()
		return 0, 0, err
	}
	st, err := g.Stat()
	if err != nil {
		g.Close()
		return 0, 0, err
	}
	return n, st.Size(), g.Close()
}

// miejsce (pod k.mu) robi miejsce na nową kopię: limit kopii i wolny RAM. Usuwa najstarsze kopie, nigdy tej
// drukowanej (chron) i tej, która właśnie powstaje (nowa).
func (k *Kopie) miejsce(gz int64, nowa, chron string) bool {
	for {
		suma := int64(0)
		for kl, w := range k.wpisy {
			if kl != nowa {
				suma += w.Gz
			}
		}
		ram := wolnyRAM()
		if suma+gz <= k.limit && (ram < 0 || ram-gz >= k.minWolny) {
			return true
		}
		if !k.usunNajstarsza(nowa, chron) {
			return false
		}
	}
}

// usunNajstarsza (pod k.mu) — false, gdy nie ma czego usunąć.
func (k *Kopie) usunNajstarsza(pomin ...string) bool {
	var l []*MetaKopii
	for kl, w := range k.wpisy {
		chroniona := false
		for _, p := range pomin {
			if p != "" && strings.EqualFold(kl, p) {
				chroniona = true
			}
		}
		if !chroniona {
			l = append(l, w)
		}
	}
	if len(l) == 0 {
		return false
	}
	sort.Slice(l, func(i, j int) bool { return l[i].Kolejnosc < l[j].Kolejnosc })
	k.usunPliki(l[0].Nazwa)
	return true
}

func (k *Kopie) usunPliki(klucz string) {
	delete(k.wpisy, klucz)
	os.Remove(k.sciezka(klucz, ".gz"))
	os.Remove(k.sciezka(klucz, ".json"))
}

// ZwolnijRAM usuwa najstarsze kopie (poza drukowaną), aż routerowi zostanie `potrzeba` wolnego RAM.
func (k *Kopie) ZwolnijRAM(potrzeba int64) {
	if k == nil {
		return
	}
	chron := k.chron()
	k.mu.Lock()
	defer k.mu.Unlock()
	for {
		if w := wolnyRAM(); w < 0 || w >= potrzeba {
			return
		}
		if !k.usunNajstarsza(chron) {
			return
		}
	}
}

// Usun — plik usunięty z karty (albo pod tą nazwą zaraz powstanie nowy): jego kopia też znika.
func (k *Kopie) Usun(nazwa string) bool {
	if k == nil {
		return false
	}
	klucz, ok := kluczKopii(nazwa)
	if !ok {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	_, byla := k.wpisy[klucz]
	_, zlecona := k.wToku[klucz]
	k.usunPod(klucz)
	return byla || zlecona
}

// UsunWszystkie — drukarka wyłączona: znikają wszystkie kopie, także zlecone. Zwraca, ile kopii było.
func (k *Kopie) UsunWszystkie() int {
	if k == nil {
		return 0
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	n := len(k.wpisy)
	for _, kl := range k.klucze() {
		k.usunPod(kl)
	}
	return n
}

// usunPod (pod k.mu) usuwa kopię i unieważnia zlecenia tej nazwy, które jeszcze trwają.
func (k *Kopie) usunPod(klucz string) {
	k.licz++
	k.gen[klucz] = k.licz
	delete(k.wToku, klucz)
	k.usunPliki(klucz)
}

// klucze (pod k.mu) — nazwy kopii gotowych i w toku.
func (k *Kopie) klucze() []string {
	l := make([]string, 0, len(k.wpisy)+len(k.wToku))
	for kl := range k.wpisy {
		l = append(l, kl)
	}
	for kl := range k.wToku {
		if k.wpisy[kl] == nil {
			l = append(l, kl)
		}
	}
	return l
}

// Jest — jest kopia tego pliku z karty (ta sama nazwa i długość).
func (k *Kopie) Jest(nazwa string, rozmiar int64) bool {
	if k == nil {
		return false
	}
	klucz, ok := kluczKopii(nazwa)
	if !ok {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	w := k.wpisy[klucz]
	return w != nil && w.Rozmiar == rozmiar
}

// JestLubBedzie — jak Jest, ale liczy też kopię, która właśnie powstaje.
func (k *Kopie) JestLubBedzie(nazwa string, rozmiar int64) bool {
	if k == nil {
		return false
	}
	klucz, ok := kluczKopii(nazwa)
	if !ok {
		return false
	}
	k.mu.Lock()
	r, wToku := k.wToku[klucz]
	k.mu.Unlock()
	return (wToku && r == rozmiar) || k.Jest(klucz, rozmiar)
}

// Razem — bajty zajęte przez kopie (gzip) i ich liczba.
func (k *Kopie) Razem() (int64, int) {
	if k == nil {
		return 0, 0
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	var s int64
	for _, w := range k.wpisy {
		s += w.Gz
	}
	return s, len(k.wpisy)
}

func (k *Kopie) Limit() int64 {
	if k == nil {
		return 0
	}
	return k.limit
}

var ErrBrakKopii = errors.New("brak kopii")

// Otworz — plik kopii (gzip) do wysłania. Otwarty plik da się przeczytać do końca, nawet gdy kopię w tym czasie usunięto.
func (k *Kopie) Otworz(nazwa string) (*os.File, MetaKopii, error) {
	if k == nil {
		return nil, MetaKopii{}, ErrBrakKopii
	}
	klucz, ok := kluczKopii(nazwa)
	if !ok {
		return nil, MetaKopii{}, ErrBrakKopii
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	w := k.wpisy[klucz]
	if w == nil {
		return nil, MetaKopii{}, ErrBrakKopii
	}
	f, err := os.Open(k.sciezka(klucz, ".gz"))
	if err != nil {
		return nil, MetaKopii{}, ErrBrakKopii
	}
	return f, *w, nil
}
