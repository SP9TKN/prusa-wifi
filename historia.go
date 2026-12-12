package main

import (
	"strconv"
	"sync"
)

// Historia temperatur do wykresów: próbka co histKrokS sekund z autoraportu drukarki (M155),
// ostatnie 24 h w pierścieniu w RAM (ok. 280 KB). Ginie przy restarcie programu albo routera.
// Przerwa w próbkach = drukarka nie była połączona albo nie miała prądu (to dzieli „sesje” na wykresach).

const (
	histKrokS   = 5
	histRozmiar = 24 * 3600 / histKrokS
)

type probkaTemp struct {
	T            int64
	D, DC, S, SC int16 // dziesiąte części °C
}

type HistoriaTemp struct {
	mu    sync.Mutex
	buf   []probkaTemp
	start int
	n     int
	ost   int64
}

func dziesiate(v float64) int16 {
	if v < -100 {
		v = -100
	}
	if v > 1000 {
		v = 1000
	}
	if v >= 0 {
		return int16(v*10 + 0.5)
	}
	return int16(v*10 - 0.5)
}

// Dodaj zapisuje odczyt, najwyżej jeden na histKrokS sekund.
func (h *HistoriaTemp) Dodaj(t int64, tp Temperatury) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t-h.ost < histKrokS {
		return
	}
	h.ost = t
	if h.buf == nil {
		h.buf = make([]probkaTemp, histRozmiar)
	}
	p := probkaTemp{T: t, D: dziesiate(tp.Dysza), DC: dziesiate(tp.DyszaCel), S: dziesiate(tp.Stol), SC: dziesiate(tp.StolCel)}
	i := (h.start + h.n) % len(h.buf)
	h.buf[i] = p
	if h.n < len(h.buf) {
		h.n++
	} else {
		h.start = (h.start + 1) % len(h.buf)
	}
}

// JSON — próbki nowsze niż od (unix s): {"krok":5,"probki":[[t,dysza,dysza_cel,stol,stol_cel],...]}.
func (h *HistoriaTemp) JSON(od int64) []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	b := make([]byte, 0, 64+h.n*32)
	b = append(b, `{"krok":`...)
	b = strconv.AppendInt(b, histKrokS, 10)
	b = append(b, `,"probki":[`...)
	pierwsza := true
	for k := 0; k < h.n; k++ {
		p := h.buf[(h.start+k)%len(h.buf)]
		if p.T <= od {
			continue
		}
		if !pierwsza {
			b = append(b, ',')
		}
		pierwsza = false
		b = append(b, '[')
		b = strconv.AppendInt(b, p.T, 10)
		for _, v := range []int16{p.D, p.DC, p.S, p.SC} {
			b = append(b, ',')
			b = strconv.AppendFloat(b, float64(v)/10, 'f', -1, 64)
		}
		b = append(b, ']')
	}
	return append(b, "]}\n"...)
}
