package main

import (
	"encoding/json"
	"os"
	"sync"
)

// Konfig — ustawienia programu (plik JSON, na routerze /etc/prusa-wifi.json).
type Konfig struct {
	Sluchaj       string  `json:"sluchaj"`         // adres serwera WWW, np. ":8080"
	Port          string  `json:"port"`            // "auto" (szuka drukarki Prusa na USB), ścieżka /dev/ttyACMx albo tcp://host:port (testy)
	Katalog       string  `json:"katalog"`         // pliki G-code (w RAM routera: /tmp/...)
	LimitPlikowMB int     `json:"limit_plikow_mb"` // łączny rozmiar skompresowanych plików
	MinWolnyRamMB int     `json:"min_wolny_ram_mb"`
	KluczAPI      string  `json:"klucz_api"`     // pusty = bez klucza (sieć domowa)
	AutoLaczenie  bool    `json:"auto_laczenie"` // łącz sam po starcie routera (bezpieczne dopiero po wyłączeniu resetu ;C32u2_RMD)
	DrukujZ       string  `json:"drukuj_z"`      // co robi „Wyślij i drukuj” z PrusaSlicera: "usb" albo "sd"
	CiszaS        int     `json:"cisza_s"`       // po ilu sekundach ciszy drukarka „nie odpowiada”
	PoOtwarciuMs  int     `json:"po_otwarciu_ms"`
	PlikKarty     string  `json:"plik_karty"`     // indeks plików skopiowanych na kartę (pusty = w katalogu); na routerze na flashu, żeby przetrwał restart
	SzybkiZapis   bool    `json:"szybki_zapis"`   // zapis na kartę kilkoma liniami naraz (okno ≤ 120 B w buforze drukarki); false = po jednej linii jak w 1.1
	LimitKopiiMB  float64 `json:"limit_kopii_mb"` // kopie plików z karty do podglądu (gzip, w RAM); 0 = bez kopii

	sciezka string
	mu      sync.Mutex
}

func domyslnyKonfig() *Konfig {
	return &Konfig{
		Sluchaj:       ":8080",
		Port:          "auto",
		Katalog:       "/tmp/prusa-wifi",
		LimitPlikowMB: 16,
		MinWolnyRamMB: 20,
		DrukujZ:       "usb",
		CiszaS:        10,
		PoOtwarciuMs:  2500,
		SzybkiZapis:   true,
		LimitKopiiMB:  8,
	}
}

func wczytajKonfig(sciezka string) (*Konfig, error) {
	k := domyslnyKonfig()
	k.sciezka = sciezka
	b, err := os.ReadFile(sciezka)
	if err != nil {
		if os.IsNotExist(err) {
			return k, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(b, k); err != nil {
		return nil, err
	}
	if k.DrukujZ != "sd" {
		k.DrukujZ = "usb"
	}
	if k.CiszaS < 2 {
		k.CiszaS = 10
	}
	return k, nil
}

func (k *Konfig) Auto() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.AutoLaczenie
}

// LimitKopii — limit kopii do podglądu w bajtach.
func (k *Konfig) LimitKopii() int64 {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.LimitKopiiMB <= 0 {
		return 0
	}
	return int64(k.LimitKopiiMB * (1 << 20))
}

func (k *Konfig) Szybki() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.SzybkiZapis
}

func (k *Konfig) TrybDrukuj() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.DrukujZ
}

func (k *Konfig) Ustaw(f func(k *Konfig)) error {
	k.mu.Lock()
	f(k)
	b, _ := json.MarshalIndent(k, "", "  ")
	sciezka := k.sciezka
	k.mu.Unlock()
	if sciezka == "" {
		return nil
	}
	tmp := sciezka + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, sciezka)
}
