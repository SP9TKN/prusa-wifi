# prusa-wifi

> 🇬🇧 English version: [README.md](README.md)

**Druk przez Wi-Fi na Prusie i3 MK3S+ wpiętej kablem USB do routera z OpenWrt.** Jeden mały program w Go na routerze
odpowiada jak OctoPrint, więc PrusaSlicer może wysyłać do niego G-code, i daje stronę WWW ze stanem drukarki,
temperaturami, plikami i sterowaniem. Drukuje przez USB prosto z routera albo najpierw kopiuje plik na kartę SD
drukarki i drukuje z karty, więc wydruk trwa dalej nawet po zaniku prądu w routerze.

<p align="center">
  <img src="docs/images/web-printing.png" width="800" alt="Strona prusa-wifi w trakcie druku z karty SD: dysza 215 °C, stół 60 °C, postęp 24 %, pliki w routerze i na karcie, sterowanie, konsola i ustawienia">
</p>
<p align="center"><sub>Druk z karty SD. Zrzuty zrobione z dołączonym symulatorem drukarki
(<code>testy/sym_drukarka.py</code>) i przykładowymi plikami, stąd połączenie <code>tcp://127.0.0.1</code> i krótki
pozostały czas.</sub></p>

## Możliwości

- **Wysyłanie z PrusaSlicera:** drukarka fizyczna z typem hosta *OctoPrint* i adresem routera. *Wyślij* zostawia plik
  w routerze, *Wyślij i drukuj* uruchamia wydruk.
- **Dwa sposoby druku:** przez USB z routera (numery linii, sumy kontrolne, powtórzenia) albo przez kartę SD drukarki.
  Plik, który już jest na karcie (ta sama nazwa i długość), nie jest kopiowany drugi raz.
- **Szybkie kopiowanie na kartę SD:** mniej więcej dwa razy szybciej niż po jednej linii (7,8 kB/s zamiast 3,7 kB/s,
  zmierzone na MK3S+), a po każdym kopiowaniu długość pliku na karcie jest sprawdzana. Zobacz
  [Jak to działa](#jak-to-działa).
- **Długie nazwy na karcie:** drukarka przyjmuje przez USB tylko nazwy 8.3 (`LAMPSH01.GCO`). prusa-wifi zapamiętuje
  pełne nazwy w małym indeksie na flashu routera i pokazuje je pod krótkimi.
- **Strona na komputer i telefon:** połączenie, temperatury dyszy i stołu, postęp z pozostałym czasem, pauza,
  wznowienie i anulowanie, pliki w routerze i na karcie, podgrzewanie, bazowanie, wyłączenie silników, pole G-code i
  konsola z ruchem na porcie.
- **Śledzi drukarkę:** pauzy i zatrzymania z pokrętła drukarki, wymianę filamentu, restarty drukarki i drukarkę, która
  przestała odpowiadać.
- **Oszczędny dla routera:** wysłane pliki leżą spakowane (gzip) w RAM-ie (`/tmp`); limit rozmiaru i sprawdzanie
  wolnej pamięci odrzucają plik, który by się nie zmieścił. Sam program zajmuje ok. 7 MB RAM-u.
- **Sam łączy się po starcie routera**, jeśli na to pozwolisz, po wyłączeniu resetu drukarki przy połączeniu (zobacz
  [Reset przy połączeniu](#reset-przy-połączeniu)).
- **Historia temperatur** z 24 godzin (próbka co 5 s) pod `/api/historia`, do własnych wykresów.
- **Kopia drukowanego pliku do podglądu G-code** (nowość w 1.3): router trzyma plik dokładnie taki, jak na karcie,
  i podaje, w którym miejscu pliku jest drukarka, więc inny program może narysować model i wydrukowaną już część.
  Zobacz [Kopia do podglądu](#kopia-do-podglądu-g-code).

<p align="center">
  <img src="docs/images/web-sd-copy.png" width="600" alt="Kopiowanie lamp_shade_0.2mm_PLA_MK3S_6h40m.gcode na kartę jako LAMPSH01.GCO w trybie szybkim: 38 %, 8,3 kB/s, zostało 19 s">
  &nbsp;
  <img src="docs/images/web-phone.png" width="183" alt="Ta sama strona na telefonie w trakcie druku">
</p>
<p align="center"><sub>Z lewej: kopiowanie pliku na kartę w trybie szybkim. Z prawej: strona na telefonie.</sub></p>

## Co jest potrzebne

- Prusa i3 MK3S+ (sprawdzone z firmware'em 3.14.1). Inne Prusy z firmware'em 3.x mogą działać, ale nie były
  sprawdzane.
- Router z OpenWrt, portem USB i pakietem `kmod-usb-acm` (drukarka pojawia się jako `/dev/ttyACM0`). Sprawdzone na
  Netgearze R6220 (MediaTek MT7621, 128 MB RAM).
- Ok. 8 MB wolnego flasha na program (mniej przy kompresującym systemie plików).
- PrusaSlicer.

## Jak to się łączy

```mermaid
flowchart LR
    PS["PrusaSlicer"] -- "HTTP, API OctoPrint" --> PW
    WB["Przeglądarka albo telefon"] -- "strona :8080" --> PW
    subgraph R["Router z OpenWrt"]
        PW["prusa-wifi"]
    end
    PW -- "USB, port szeregowy 115200 Bd" --> P["Prusa MK3S+"]
    P --- SD[("Karta SD")]
```

## Instalacja na OpenWrt

1. Sprawdź architekturę routera (`grep ARCH /etc/openwrt_release`) i weź pasujący plik z
   [najnowszego wydania](../../releases/latest):

   | `DISTRIB_ARCH` zaczyna się od | Plik | Typowe routery |
   |---|---|---|
   | `mipsel_` | `prusa-wifi-1.3-linux-mipsle-softfloat` | MediaTek MT7621, MT76x8 (ramips) — **sprawdzony** |
   | `mips_` | `prusa-wifi-1.3-linux-mips-softfloat` | Atheros, Qualcomm (ath79) |
   | `arm_cortex-a7`, `arm_cortex-a9`, … | `prusa-wifi-1.3-linux-armv7` | IPQ40xx, mvebu |
   | `aarch64_` | `prusa-wifi-1.3-linux-arm64` | MediaTek Filogic, 64-bitowe Raspberry Pi |
   | `x86_64` | `prusa-wifi-1.3-linux-amd64` | komputery x86 |

   Na prawdziwym sprzęcie działała tylko wersja `mipsle`. Pozostałe są budowane tak samo, ale niesprawdzone.

2. Zainstaluj sterownik portu USB: `opkg update && opkg install kmod-usb-acm` (w OpenWrt z apk:
   `apk add kmod-usb-acm`). Podłącz drukarkę i sprawdź, czy pojawił się `/dev/ttyACM0`.

3. Skopiuj pliki z komputera (`ROUTER` to adres routera):

   ```sh
   scp -O prusa-wifi-1.3-linux-mipsle-softfloat root@ROUTER:/usr/bin/prusa-wifi
   scp -O openwrt/prusa-wifi.init root@ROUTER:/etc/init.d/prusa-wifi
   scp -O openwrt/prusa-wifi.json root@ROUTER:/etc/prusa-wifi.json
   ```

4. Na routerze:

   ```sh
   chmod +x /usr/bin/prusa-wifi /etc/init.d/prusa-wifi
   /etc/init.d/prusa-wifi enable
   /etc/init.d/prusa-wifi start
   logread -e prusa-wifi
   ```

5. Otwórz `http://ROUTER:8080` i naciśnij *Połącz*.

6. Żeby program przetrwał aktualizację OpenWrt, dopisz te linie do `/etc/sysupgrade.conf`, a po aktualizacji
   zainstaluj jeszcze raz `kmod-usb-acm`:

   ```
   /usr/bin/prusa-wifi
   /etc/init.d/prusa-wifi
   /etc/prusa-wifi.json
   /etc/prusa-wifi-karta.idx
   ```

Skrypt startowy ustawia `GOMEMLIMIT=24MiB GOGC=50`, żeby Go wcześniej oddawało pamięć na małym routerze.

### PrusaSlicer

Dodaj drukarkę fizyczną (ikona koła zębatego obok wyboru drukarki), wybierz typ hosta **OctoPrint**, jako adres wpisz
`ROUTER:8080`, a klucz API zostaw pusty (albo wpisz `klucz_api` z ustawień). *Test* powinien zgłosić działające
połączenie; `http://ROUTER:8080/api/version` pokazuje `OctoPrint 1.10.0 (prusa-wifi 1.3)`.

Co robi *Wyślij i drukuj*, ustawia się na stronie (*Ustawienia*): druk przez USB z routera albo zapis na kartę SD i
druk z karty.

### Reset przy połączeniu

MK3S+ restartuje się przy każdym otwarciu portu USB. Gdyby router uruchomił się ponownie w trakcie druku z karty,
program zrestartowałby drukarkę i przerwał wydruk. W *Ustawieniach* przycisk *Wyłącz reset przy połączeniu* wysyła
`;C32u2_RMD`, które rozumie układ USB drukarki; drukarka odpowiada *Reset mode deactivated*. Potem można ustawić
`auto_laczenie` na `true`. Przed aktualizacją firmware'u drukarki przez USB naciśnij *Przywróć reset* (`;C32u2_RME`),
bo aktualizacja potrzebuje resetu.

## Ustawienia

`/etc/prusa-wifi.json` (każdy klucz jest opcjonalny; ustawienia zmienione na stronie program zapisuje z powrotem do
tego pliku):

| Klucz | Domyślnie | Znaczenie |
|---|---|---|
| `sluchaj` | `:8080` | adres i port serwera WWW |
| `port` | `auto` | `auto` szuka Prusy (producent USB `2c99`) wśród `/dev/ttyACM*`; albo ścieżka, np. `/dev/ttyACM0` |
| `katalog` | `/tmp/prusa-wifi` | katalog na wysłane pliki (w RAM-ie) |
| `limit_plikow_mb` | `16` | limit dla wszystkich plików razem, po spakowaniu |
| `min_wolny_ram_mb` | `20` | plik jest odrzucany, jeśli routerowi zostałoby mniej wolnej pamięci |
| `klucz_api` | pusty | klucz API dla ścieżek OctoPrint; pusty = bez klucza |
| `auto_laczenie` | `false` | łącz z drukarką po starcie programu |
| `drukuj_z` | `usb` | co robi *Wyślij i drukuj*: `usb` drukuje z routera, `sd` kopiuje na kartę i drukuje z karty |
| `cisza_s` | `10` | po ilu sekundach ciszy drukarka „nie odpowiada” |
| `po_otwarciu_ms` | `2500` | czekanie po otwarciu portu, aż drukarka wystartuje |
| `plik_karty` | w `katalog` | indeks plików skopiowanych na kartę (długie nazwy); trzymaj go na flashu, np. `/etc/prusa-wifi-karta.idx` |
| `szybki_zapis` | `true` | szybkie kopiowanie na kartę; `false` kopiuje po jednej linii |
| `limit_kopii_mb` | `8` | największa [kopia do podglądu](#kopia-do-podglądu-g-code), po kompresji; `0` wyłącza kopie |

Opcje wiersza poleceń mają pierwszeństwo przed plikiem: `-konfig ŚCIEŻKA` (domyślnie `/etc/prusa-wifi.json`), `-port`,
`-sluchaj`, `-katalog` i `-cisza`.

## Jak to działa

### Druk przez USB

Każda linia dostaje numer i sumę kontrolną (`N123 G1 X10*71`). Program wysyła następną linię po `ok` drukarki i
powtarza linie po `Resend: N`. Temperatury przychodzą z autoraportu drukarki (`M155`), pozostały czas z `M73`. Pauza i
wznowienie to `M601` i `M602`. Taki wydruk zależy od routera: jeśli router padnie, wydruk staje.

### Druk z karty SD

`M28 NAZWA.GCO` otwiera plik na karcie, każda kolejna linia trafia do pliku, a `M29` go zamyka. Potem `M23` i `M24`
uruchamiają druk. Od tej chwili router tylko pyta o postęp, więc drukarka drukuje dalej, nawet gdy router albo Wi-Fi
padnie. Krótka nazwa powstaje z pierwszych sześciu liter i cyfr nazwy pliku i numeru (`lamp_shade_…` →
`LAMPSH01.GCO`).

### Szybkie kopiowanie na kartę SD

Wysyłanie po jednej linii i czekanie na `ok` sprawia, że port przez większość czasu stoi. Wysyłanie kilku linii naraz
jest na MK3S+ ryzykowne przez dwie rzeczy w firmware'ze (3.14.1):

- bufor odbiorczy mieści 127 bajtów, a bajty, które przyjdą, gdy jest pełny, giną;
- po błędzie transmisji firmware opróżnia bufor i prosi o powtórzenie, ale w trakcie zapisu pliku zapisuje *każdą*
  przyjętą linię. Reszta linii, która doszła po opróżnieniu bufora, nie ma numeru i trafiłaby do pliku.

Dlatego prusa-wifi:

1. trzyma w buforze drukarki najwyżej 120 bajtów niepotwierdzonych linii;
2. w trakcie kopiowania kończy każdą linię znakiem `*`. Firmware obcina linię na pierwszej `*`, więc plik się nie
   zmienia, ale reszta przerwanej linii zawiera teraz `*` bez numeru i firmware ją odrzuca (*No Line Number with
   checksum*), zamiast zapisać;
3. po prośbie o powtórzenie czeka, aż drukarka odpowie na wszystkie wysłane linie, i wznawia od linii, o którą
   prosiła. Po pięciu błędach w jednym kopiowaniu dokańcza po jednej linii;
4. po `M29` odczytuje długość pliku na karcie (`M20 L T`) i porównuje z tym, co wysłał. Jeśli się różni, usuwa plik i
   kopiuje go jeszcze raz po jednej linii. Jeśli i ta kopia się nie zgadza, plik zostaje w routerze, a strona pokazuje
   błąd.

Na MK3S+ daje to 7,8 kB/s zamiast 3,7 kB/s. Testy przepuszczają to samo kopiowanie przez model portu szeregowego
firmware'u z losowymi błędami bajtów i sprawdzają, że zły plik nigdy nie zostaje uznany za dobry.

### Kopia do podglądu G-code

Drukarka nie oddaje przez USB plików z karty, więc podgląd G-code na innym urządzeniu w sieci nie ma czego pokazać.
Od wersji 1.3 router trzyma kopię pliku, który zapisuje na kartę, bajt w bajt taką, jak na karcie: polecenia bez
komentarzy, bez białych znaków na brzegach, każda linia zakończona CR LF, bez linii z `M28` albo `M29` (drukarka
zakończyłaby na nich plik). Pozycja, którą drukarka podaje w czasie druku z karty (`M27`, *SD printing byte X/Y*),
wskazuje więc to samo miejsce w kopii. Kopia leży skompresowana w RAM (`<katalog>/kopie`); plik na 2 godziny druku to
ok. 0,8 MB.

Kopia służy do oglądania bieżącego wydruku, więc router trzyma jedną: ostatnio wysłanego pliku (i drukowanego, jeśli to
inny plik). Znika po zakończeniu jego druku (udanym, anulowanym albo z błędem), po wysłaniu na kartę następnego pliku,
po usunięciu pliku z karty oraz po wyłączeniu albo restarcie drukarki. Plik, który już jest na karcie i przyjdzie
z PrusaSlicera jeszcze raz, dostaje nową kopię bez ponownego zapisu na kartę. Plik, którego kopia byłaby większa niż
`limit_kopii_mb`, nie dostaje jej, a kopiowanie na kartę i tak się odbywa. Wysyłane pliki mają pierwszeństwo: gdy
routerowi brakuje RAM na wysyłany plik, kopia znika.

- `GET /api/kopia?nazwa=NAZWA.GCO` zwraca kopię (`text/plain`; z `Accept-Encoding: gzip` zapisany gzip bez zmian,
  inaczej rozpakowywany w trakcie wysyłania). Nagłówki `X-Kopia-Rozmiar` i `X-Kopia-Kiedy` podają rozmiar na karcie
  i czas skopiowania pliku (sekundy uniksowe). Bez kopii: `404 {"blad": "brak kopii"}`. Wielkość liter w nazwie nie ma
  znaczenia. W trakcie kopiowania na kartę albo druku przez USB pobieranie jest spowolnione, żeby im nie przeszkadzało.
- `GET /api/stan` ma pola `stan.sd_pliki[].kopia` (router ma kopię tego pliku o tym samym rozmiarze),
  `stan.druk.sd_nazwa` (nazwa 8.3 drukowanego pliku), `stan.druk.bajt` i `stan.druk.bajty` (pozycja i rozmiar: z `M27`
  przy druku z karty, wysłane bajty przy druku przez USB) oraz `pamiec.kopie_gz`, `pamiec.kopie_limit`,
  `pamiec.kopie_ile`.

### Czas

Programy w Go na OpenWrt nie mają bazy stref czasowych, więc konsola pokazuje czas polski (CET/CEST, z wbudowanymi
regułami czasu letniego UE).

## Budowanie

Go 1.27 lub nowsze:

```sh
# router z MediaTek MT7621 (OpenWrt ramips/mt7621)
CGO_ENABLED=0 GOOS=linux GOARCH=mipsle GOMIPS=softfloat go build -trimpath -ldflags "-s -w" -o prusa-wifi .
```

Inne platformy: `GOARCH=mips GOMIPS=softfloat`, `GOARCH=arm GOARM=7`, `GOARCH=arm64`, `GOARCH=amd64`. Port szeregowy
działa tylko na Linuksie; na innych systemach program może rozmawiać z symulatorem przez `tcp://HOST:PORT`.

## Testy

- `go test ./...` uruchamia testy jednostkowe.
- `python testy/test_calosc.py` sprawdza cały program z symulatorem drukarki `testy/sym_drukarka.py`: wysyłanie, druk
  przez USB i z karty, pauzy, restarty drukarki, akcje z pokrętła, kopiowanie na kartę przez model portu szeregowego
  firmware'u z błędami transmisji oraz kopie do podglądu. Jest napisany pod Windows i uruchamia `prusa-wifi.exe` z katalogu głównego
  repozytorium, więc najpierw zbuduj go poleceniem `go build -o prusa-wifi.exe .`.

## Bezpieczeństwo

Strona i jej API nie mają logowania. Uruchamiaj prusa-wifi tylko w zaufanej sieci domowej i nie otwieraj portu 8080 do
internetu ani do sieci dla gości. `klucz_api` chroni tylko ścieżki OctoPrint, których używa PrusaSlicer.

Drukarka 3D grzeje się do ponad 200 °C. Nie zostawiaj wydruku bez nadzoru tylko dlatego, że da się go uruchomić z
innego pokoju.

## Brak powiązań

prusa-wifi to niezależny projekt, niezwiązany z Prusa Research ani z projektem OctoPrint. Odpowiada tylko na tę część
API OctoPrint, której PrusaSlicer używa do wysyłania plików.

## Licencja

[GPL-3.0](LICENSE) © 2026 SP9TKN.

**Narzędzia:** program powstał z pomocą [Claude Code](https://claude.com/claude-code) (Anthropic) — asystent AI
do pisania kodu, testów i dokumentacji.
