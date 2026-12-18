# prusa-wifi

> 🇵🇱 Polish version: [README.pl.md](README.pl.md)

> [!IMPORTANT]
> **🇵🇱 The program is in Polish** (the web page, its messages and the code comments). The
> [web page guide](#the-web-page) below translates every section and button.

**Wi-Fi printing for a Prusa i3 MK3S+ plugged into the USB port of an OpenWrt router.** One small Go program on the
router answers like OctoPrint, so PrusaSlicer can send G-code to it, and serves a web page with the printer's status,
temperatures, files and controls. It prints over USB straight from the router, or copies the file to the printer's
SD card first and prints from the card, so the print goes on even if the router loses power.

<p align="center">
  <img src="docs/images/web-printing.png" width="800" alt="The prusa-wifi web page while printing from the SD card: nozzle 215 °C, bed 60 °C, progress 24 %, files on the router and on the card, controls, console and settings">
</p>
<p align="center"><sub>Printing from the SD card. The screenshots were taken with the bundled printer simulator
(<code>testy/sym_drukarka.py</code>) and example files, hence the <code>tcp://127.0.0.1</code> connection and the
short time left.</sub></p>

## Features

- **Upload from PrusaSlicer:** add a physical printer with the host type *OctoPrint* and the router's address.
  *Upload* keeps the file on the router, *Upload and Print* starts the print.
- **Two ways to print:** over USB from the router (line numbers, checksums, resends), or through the printer's SD
  card. A file that is already on the card (same name, same length) is not copied again.
- **Fast copy to the SD card:** about twice as fast as one line at a time (7.8 kB/s against 3.7 kB/s, measured on a
  MK3S+), and the file length on the card is checked after every copy. See [How it works](#how-it-works).
- **Long names on the card:** the printer accepts only 8.3 names for files written over USB (`LAMPSH01.GCO`).
  prusa-wifi keeps the original names in a small index on the router's flash and shows them under the short names.
- **A web page for a computer or a phone:** connection, nozzle and bed temperatures, progress with the time left,
  pause, resume and cancel, files on the router and on the card, preheat, home, motors off, a G-code box and a
  console with the serial traffic.
- **Follows the printer:** pauses and stops from the printer's knob, filament changes, printer restarts and a
  printer that stops answering.
- **Light on the router:** uploaded files are kept gzipped in RAM (`/tmp`); a size limit and a free-RAM check refuse
  an upload that would not fit. The program uses about 7 MB of RAM.
- **Connects by itself after the router starts**, if you allow it, once the printer's reset on connect is off (see
  [Reset on connect](#reset-on-connect)).
- **Temperature history** for 24 hours (a sample every 5 s) at `/api/historia`, for your own charts.
- **A copy of the printed file for a G-code preview** (new in 1.3): the router keeps the file exactly as it is on the
  card and tells where the printer is in it, so another program can draw the model and the part already printed. See
  [Preview copy](#preview-copy-for-a-g-code-viewer).

<p align="center">
  <img src="docs/images/web-sd-copy.png" width="600" alt="Copying lamp_shade_0.2mm_PLA_MK3S_6h40m.gcode to the card as LAMPSH01.GCO in fast mode: 38 %, 8.3 kB/s, 19 s left">
  &nbsp;
  <img src="docs/images/web-phone.png" width="183" alt="The same page on a phone while printing">
</p>
<p align="center"><sub>Left: a file being copied to the card in fast mode (<i>zapisywanie… · szybko</i>).
Right: the page on a phone.</sub></p>

## What you need

- A Prusa i3 MK3S+ (tested with firmware 3.14.1). Other Prusa printers with the 3.x firmware may work, but were not
  tried.
- A router with OpenWrt, a USB port and the `kmod-usb-acm` package (the printer appears as `/dev/ttyACM0`). Tested on
  a Netgear R6220 (MediaTek MT7621, 128 MB RAM).
- About 8 MB of free flash for the program (less on a compressed file system).
- PrusaSlicer.

## How it fits together

```mermaid
flowchart LR
    PS["PrusaSlicer"] -- "HTTP, OctoPrint API" --> PW
    WB["Browser or phone"] -- "web page :8080" --> PW
    subgraph R["OpenWrt router"]
        PW["prusa-wifi"]
    end
    PW -- "USB serial, 115200 Bd" --> P["Prusa MK3S+"]
    P --- SD[("SD card")]
```

## Installation on OpenWrt

1. Check the router's architecture with `grep ARCH /etc/openwrt_release` and take the matching file from the
   [latest release](../../releases/latest):

   | `DISTRIB_ARCH` starts with | File | Typical routers |
   |---|---|---|
   | `mipsel_` | `prusa-wifi-1.3-linux-mipsle-softfloat` | MediaTek MT7621, MT76x8 (ramips) — **tested** |
   | `mips_` | `prusa-wifi-1.3-linux-mips-softfloat` | Atheros, Qualcomm (ath79) |
   | `arm_cortex-a7`, `arm_cortex-a9`, … | `prusa-wifi-1.3-linux-armv7` | IPQ40xx, mvebu |
   | `aarch64_` | `prusa-wifi-1.3-linux-arm64` | MediaTek Filogic, 64-bit Raspberry Pi |
   | `x86_64` | `prusa-wifi-1.3-linux-amd64` | x86 computers |

   Only the `mipsle` build has run on real hardware. The others are built the same way, but untested.

2. Install the USB serial driver: `opkg update && opkg install kmod-usb-acm` (on OpenWrt with apk:
   `apk add kmod-usb-acm`). Plug in the printer and check that `/dev/ttyACM0` appears.

3. Copy the files from your computer (`ROUTER` is the router's address):

   ```sh
   scp -O prusa-wifi-1.3-linux-mipsle-softfloat root@ROUTER:/usr/bin/prusa-wifi
   scp -O openwrt/prusa-wifi.init root@ROUTER:/etc/init.d/prusa-wifi
   scp -O openwrt/prusa-wifi.json root@ROUTER:/etc/prusa-wifi.json
   ```

4. On the router:

   ```sh
   chmod +x /usr/bin/prusa-wifi /etc/init.d/prusa-wifi
   /etc/init.d/prusa-wifi enable
   /etc/init.d/prusa-wifi start
   logread -e prusa-wifi
   ```

5. Open `http://ROUTER:8080` and press *Połącz* (Connect).

6. To keep the program through an OpenWrt upgrade, add these lines to `/etc/sysupgrade.conf`, and install
   `kmod-usb-acm` again after the upgrade:

   ```
   /usr/bin/prusa-wifi
   /etc/init.d/prusa-wifi
   /etc/prusa-wifi.json
   /etc/prusa-wifi-karta.idx
   ```

The init script sets `GOMEMLIMIT=24MiB GOGC=50`, so the Go runtime gives memory back early on a small router.

### PrusaSlicer

Add a physical printer (the cog icon next to the printer selection), choose the host type **OctoPrint**, enter
`ROUTER:8080` as the address and leave the API key empty (or enter `klucz_api` from the configuration). *Test* should
say that the connection works; `http://ROUTER:8080/api/version` shows `OctoPrint 1.10.0 (prusa-wifi 1.3)`.

What *Upload and Print* does is set on the web page (*Ustawienia*): print over USB from the router, or copy to the SD
card and print from the card.

### Reset on connect

A MK3S+ restarts whenever its USB port is opened. If the router restarted during a print from the card, the program
would restart the printer and end that print. In *Ustawienia* (Settings), *Wyłącz reset przy połączeniu* sends
`;C32u2_RMD`, which the printer's USB chip understands; the printer answers *Reset mode deactivated*. After that you
can set `auto_laczenie` to `true`. Before you update the printer's firmware over USB, press *Przywróć reset*
(`;C32u2_RME`), because the firmware update needs the reset.

## Configuration

`/etc/prusa-wifi.json` (every key is optional; settings changed on the web page are saved back to this file):

| Key | Default | Meaning |
|---|---|---|
| `sluchaj` | `:8080` | address and port of the web server |
| `port` | `auto` | `auto` looks for a Prusa (USB vendor `2c99`) among `/dev/ttyACM*`; or a path such as `/dev/ttyACM0` |
| `katalog` | `/tmp/prusa-wifi` | folder for the uploaded files (in RAM) |
| `limit_plikow_mb` | `16` | limit for all files together, gzipped |
| `min_wolny_ram_mb` | `20` | an upload is refused if the router would have less free RAM |
| `klucz_api` | empty | API key for the OctoPrint endpoints; empty means no key |
| `auto_laczenie` | `false` | connect to the printer when the program starts |
| `drukuj_z` | `usb` | what *Upload and Print* does: `usb` prints from the router, `sd` copies to the card and prints from it |
| `cisza_s` | `10` | seconds of silence after which the printer counts as not answering |
| `po_otwarciu_ms` | `2500` | wait after opening the port, while the printer starts |
| `plik_karty` | in `katalog` | index of the files copied to the card (long names); keep it on flash, e.g. `/etc/prusa-wifi-karta.idx` |
| `szybki_zapis` | `true` | fast copy to the card; `false` copies one line at a time |
| `limit_kopii_mb` | `8` | largest [preview copy](#preview-copy-for-a-g-code-viewer), gzipped; `0` turns the copies off |

Command-line options override the file: `-konfig PATH` (default `/etc/prusa-wifi.json`), `-port`, `-sluchaj`,
`-katalog` and `-cisza`.

## The web page

| Section | In English | What is there |
|---|---|---|
| **Drukarka** | Printer | connection, firmware, temperatures (*Dysza* nozzle, *Stół* bed); *Połącz* / *Rozłącz* connect / disconnect |
| **Wydruk** | Print | file, source (*router (USB)* or *karta SD drukarki*), progress, *Pozostało* time left; *Pauza*, *Wznów*, *Anuluj* pause, resume, cancel |
| **Zapis na kartę SD** | Copy to the SD card | file → short name, speed, time left; *Przerwij zapis* stops the copy |
| **Wyślij plik** | Upload a file | *Po wysłaniu* (after the upload): keep it on the router, print over USB, copy to the card and print, or only copy to the card |
| **Pliki w routerze** | Files on the router | *Drukuj* print over USB, *Karta + druk* copy to the card and print, *Na kartę* copy to the card, *Usuń* delete |
| **Karta SD drukarki** | The printer's SD card | short name, original name, size; *Drukuj* print, *Usuń* delete, *Odśwież listę* refresh |
| **Sterowanie** | Controls | *Podgrzej PLA / PETG* preheat, *Wyłącz grzanie* heaters off, *Bazowanie* home, *Silniki wył.* motors off, a G-code box |
| **Konsola** | Console | sent lines (`>`), printer answers (`<`) and the program's messages (`!`) |
| **Ustawienia** | Settings | what *Upload and Print* does, fast or one-line copy to the card, reset on connect |

The badge in the top right corner shows the state: *Gotowa* (ready), *Drukuje* (printing), *Zapis na kartę* (copying
to the card).

## How it works

### Printing over USB

Every line gets a line number and a checksum (`N123 G1 X10*71`). The program sends the next line after the printer's
`ok` and repeats lines after `Resend: N`. Temperatures come from the printer's auto-report (`M155`), the time left from
`M73`. Pause and resume use `M601` and `M602`. The print depends on the router: if the router goes down, the print
stops.

### Printing from the SD card

`M28 NAME.GCO` opens a file on the card, every following line goes into the file, and `M29` closes it. Then `M23` and
`M24` start the print. From then on the router only asks for progress, so the printer carries on even if the router or
the Wi-Fi goes down. The short name is made from the first six letters and digits of the file name and a number
(`lamp_shade_…` → `LAMPSH01.GCO`).

### Fast copy to the SD card

Writing one line and waiting for `ok` leaves the serial line idle most of the time. Sending several lines at once is
risky on a MK3S+ because of two things in the firmware (3.14.1):

- the receive buffer holds 127 bytes, and bytes that arrive when it is full are lost;
- after a transmission error the firmware empties the buffer and asks for a resend, but while it writes a file it saves
  *every* line it accepts. The rest of a line that arrives after the buffer was emptied has no line number, and would
  end up in the file.

So prusa-wifi:

1. keeps at most 120 bytes of unconfirmed lines in the printer's buffer;
2. ends every line with `*` while copying. The firmware cuts a line at its first `*`, so the file does not change, but
   the rest of a broken line now contains `*` without a line number, and the firmware rejects it (*No Line Number with
   checksum*) instead of writing it;
3. after a resend request, waits until the printer has answered every line in flight, then goes on from the line the
   printer asked for. After five errors in one copy it continues one line at a time;
4. after `M29` reads the file's length on the card (`M20 L T`) and compares it with what it sent. If they differ, it
   deletes the file and copies it again one line at a time. If the second copy is wrong too, the file stays on the
   router and the page shows an error.

On a MK3S+ this gives 7.8 kB/s instead of 3.7 kB/s. The tests run the same copy through a model of the firmware's
serial port with random byte errors, and check that a wrong file is never reported as good.

### Preview copy for a G-code viewer

The printer cannot send a file from its card back over USB, so a G-code viewer elsewhere on the network has nothing to
show. Since 1.3 the router keeps a copy of the file it writes to the card, byte for byte as it is on the card:
commands without comments, trimmed, each line ending in CR LF, without lines containing `M28` or `M29` (the printer
would end the file on them). The byte position the printer reports while printing from the card (`M27`, *SD printing
byte X/Y*) therefore points to the same place in the copy. The copy is gzipped in RAM (`<katalog>/kopie`); a typical
2-hour print takes about 0.8 MB.

The copy is meant for watching the current print, so the router keeps one: of the file sent last (and of the file being
printed, if that is another one). It is removed when its print ends (finished, cancelled or failed), when the next file
is sent to the card, when the file is deleted from the card, and when the printer is switched off or restarts. A file
that is already on the card and is sent again from PrusaSlicer gets a new copy without being written to the card
again. A file whose copy would be larger than `limit_kopii_mb` gets none, and the copy to the card goes ahead anyway. Uploads come first:
if the router runs short of RAM for an upload, the copy goes.

- `GET /api/kopia?nazwa=NAME.GCO` returns the copy (`text/plain`; with `Accept-Encoding: gzip` the stored gzip as is,
  otherwise unpacked while it is sent). The headers `X-Kopia-Rozmiar` and `X-Kopia-Kiedy` give the size on the card and
  the time the file was copied (Unix seconds). Without a copy: `404 {"blad": "brak kopii"}`. The name is not
  case-sensitive. While a copy to the card or a print over USB is running, the download is slowed down so that it does
  not get in their way.
- `GET /api/stan` has the fields `stan.sd_pliki[].kopia` (the router has a copy of this file with the same size),
  `stan.druk.sd_nazwa` (the 8.3 name of the printed file), `stan.druk.bajt` and `stan.druk.bajty` (position and size:
  from `M27` when printing from the card, bytes sent when printing over USB), and `pamiec.kopie_gz`,
  `pamiec.kopie_limit`, `pamiec.kopie_ile`.

### Time

Go programs on OpenWrt have no time zone database, so the console shows Polish time (CET/CEST, with the EU summer time
rules built in).

## Building

Go 1.27 or newer:

```sh
# a router with MediaTek MT7621 (OpenWrt ramips/mt7621)
CGO_ENABLED=0 GOOS=linux GOARCH=mipsle GOMIPS=softfloat go build -trimpath -ldflags "-s -w" -o prusa-wifi .
```

Other targets: `GOARCH=mips GOMIPS=softfloat`, `GOARCH=arm GOARM=7`, `GOARCH=arm64`, `GOARCH=amd64`. The serial port
works only on Linux; on other systems the program can talk to the simulator over `tcp://HOST:PORT`.

## Tests

- `go test ./...` runs the unit tests.
- `python testy/test_calosc.py` runs the whole program against the printer simulator `testy/sym_drukarka.py`: uploads,
  printing over USB and from the card, pauses, printer restarts, actions from the printer's knob, copies to the card
  through a model of the firmware's serial port with transmission errors, and the preview copies. It is written for Windows and starts
  `prusa-wifi.exe` from the repository root, so build that first with `go build -o prusa-wifi.exe .`.

## Security

The web page and its API have no login. Run prusa-wifi only on a home network you trust, and do not open port 8080 to
the internet or to a guest network. `klucz_api` protects only the OctoPrint endpoints used by PrusaSlicer.

A 3D printer heats up to over 200 °C. Do not leave a print unattended just because you can start it from another room.

## Not affiliated

prusa-wifi is an independent project, not connected with Prusa Research or the OctoPrint project. It implements only
the part of the OctoPrint API that PrusaSlicer uses to upload files.

## License

[GPL-3.0](LICENSE) © 2026 SP9TKN.

**Tools:** developed with [Claude Code](https://claude.com/claude-code) (Anthropic) — AI assistant used for
coding, testing and documentation.
