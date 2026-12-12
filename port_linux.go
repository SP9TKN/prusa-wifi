//go:build linux

package main

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// otworzPort otwiera port drukarki: 115200 8N1, tryb surowy, bez HUPCL
// (po zamknięciu DTR zostaje — ponowne otwarcie nie resetuje drukarki).
func otworzPort(nazwa string) (io.ReadWriteCloser, error) {
	if strings.HasPrefix(nazwa, "tcp://") {
		return net.DialTimeout("tcp", nazwa[6:], 5*time.Second)
	}
	fd, err := unix.Open(nazwa, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	t, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	t.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON | unix.IXOFF | unix.IXANY
	t.Oflag &^= unix.OPOST
	t.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	t.Cflag &^= unix.CSIZE | unix.PARENB | unix.CSTOPB | unix.CRTSCTS | unix.HUPCL | unix.CBAUD
	t.Cflag |= unix.CS8 | unix.CREAD | unix.CLOCAL | unix.B115200
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, t); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), nazwa), nil
}

func czytajSys(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// usbDlaTty zwraca katalog urządzenia USB w /sys dla ttyACMx.
func usbDlaTty(tty string) string {
	dev, err := filepath.EvalSymlinks(filepath.Join("/sys/class/tty", tty, "device"))
	if err != nil {
		return ""
	}
	return filepath.Dir(dev)
}

// znajdzACM szuka drukarki Prusa (USB 2c99) wśród ttyACM*. Zwraca ścieżkę i znacznik bus-dev.
func znajdzACM() (string, string) {
	m, _ := filepath.Glob("/sys/class/tty/ttyACM*")
	for _, t := range m {
		usb := usbDlaTty(filepath.Base(t))
		if usb == "" || czytajSys(filepath.Join(usb, "idVendor")) != "2c99" {
			continue
		}
		return "/dev/" + filepath.Base(t), znacznikUSB(usb)
	}
	return "", ""
}

func znacznikUSB(usb string) string {
	return czytajSys(filepath.Join(usb, "busnum")) + "-" + czytajSys(filepath.Join(usb, "devnum"))
}

func znacznikDla(sciezka string) string {
	usb := usbDlaTty(filepath.Base(sciezka))
	if usb == "" {
		return ""
	}
	return znacznikUSB(usb)
}
