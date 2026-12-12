//go:build !linux

package main

import (
	"errors"
	"io"
	"net"
	"strings"
	"time"
)

// Poza Linuksem (testy na Windows) obsługujemy tylko symulator przez tcp://.
func otworzPort(nazwa string) (io.ReadWriteCloser, error) {
	if strings.HasPrefix(nazwa, "tcp://") {
		return net.DialTimeout("tcp", nazwa[6:], 5*time.Second)
	}
	return nil, errors.New("port szeregowy obsługiwany tylko na Linuksie")
}

func znajdzACM() (string, string)       { return "", "" }
func znacznikDla(sciezka string) string { return "" }
