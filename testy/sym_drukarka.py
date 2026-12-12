#!/usr/bin/env python3
"""Symulator Prusy MK3S (firmware 3.x) po TCP — do testów prusa-wifi.

Zachowanie wzorowane na Prusa-Firmware (gałąź MK3): numery linii i sumy kontrolne,
"Error:...", "Resend: N" + "ok" i opróżnienie bufora po błędzie, M110, M155 (autoraport),
busy: processing / paused for user, //action:pause|paused|resume|resumed|cancel,
M601/M602/M603, karta SD: M20/M23/M24/M27/M28/M29/M30, M73 bez parametrów.
Reset przy połączeniu (DTR) — jak prawdziwa drukarka (wyłączany --bez-resetu).

Sterowanie (UDP na --sterowanie): lcd_pauza, lcd_wznow, lcd_stop, restart, wylacz, wlacz,
sd_lcd_start NAZWA, wyczysc, zrzut ŚCIEŻKA, stan, ustaw KLUCZ WARTOŚĆ, fragment N, przestoj S.

Tryb UART (--uart albo „ustaw uart 1”): port jak w firmware 3.14.1 (cmdqueue.cpp get_command, MarlinSerial.h):
bajty idą „drutem” w tempie 115200 bodów do bufora RX 128 (mieści 127 B, nadmiar ginie), get_command czyta znak po
znaku do kolejki 4 poleceń, błąd linii czyści bufor RX („Resend” + „ok”) — reszta linii, która doszła później, jest
przyjmowana jako polecenie bez numeru (przy zapisie na kartę ląduje w pliku). „Full RX Buffer” przy 127 B w buforze.
M29 przy zapisie: „Done saving file.” bez „ok” (Marlin_main.cpp loop).
"""
import argparse
import collections
import json
import queue
import random
import socket
import threading
import time


def xor(s):
    c = 0
    for ch in s.encode():
        c ^= ch
    return c


class Drukarka:
    def __init__(s, a):
        s.a = a
        s.lock = threading.RLock()
        s.conn = None
        s.wlaczona = True
        s.last_n = 0
        s.autoreport = 0
        s.T, s.Tc, s.B, s.Bc = 22.0, 0.0, 21.0, 0.0
        s.wykonane = []
        s.sd_wykonane = []
        s.karta = {}
        s.usuniete = {}   # pliki usunięte M30 (do porównań w testach)
        s.karta_fat = {}  # nazwa -> (data FAT<<16|czas, długa nazwa): pliki "z komputera"; z M28 = 1.01.2000, bez długiej
        s.zapis = None
        s.wybrany = None
        s.sd = None
        s.pauza = False
        s.rx = queue.Queue()
        s.boot_do = 0.0
        s.reset_wylaczony = a.bez_resetu
        s.stat = dict(bledy_cs=0, zgubione_ok=0, linie=0, resety=0, polaczenia=0,
                      full_rx=0, zgubione_rx=0, max_ring=0, bledy_uart=0, bledy_linii=0, bez_numeru_w_zapisie=0, przestoje=0)
        # tryb UART
        s.drut = bytearray()           # bajty w drodze z routera (USB + linia szeregowa 32u2 → 2560)
        s.drut_lock = threading.Lock()
        s.ring = collections.deque()   # bufor odbiorczy drukarki (najwyżej 127 B)
        s.cmdq = collections.deque()   # przyjęte polecenia (bez numeru i sumy), najwyżej 4
        s.lin = bytearray()            # get_command: zbierana linia
        s.komentarz = False
        s.linii_drutem = 0
        s.fragment_przy = 0            # „fragment N”: w N-tej linii od teraz „*” zamienia się w koniec linii
        s.wstrzymaj_drut = False
        s.przestoj = 0.0               # „przestoj S”: jednorazowy przestój karty SD przy najbliższym zapisie linii
        s.zapis_bajty = 0
        s.wtracenie_przy = 0            # „wtracenie N TEKST”: po N-tej linii od teraz do bufora trafia linia TEKST bez numeru
        s.wtracenie = b""

    # ---------- wyjście ----------
    def send(s, l):
        with s.lock:
            c = s.conn
            if c is None or not s.wlaczona:
                return
            try:
                c.sendall((l + "\n").encode())
            except OSError:
                pass

    def ok(s, zgubialne=False):
        if zgubialne and random.random() < s.a.p_ok:
            s.stat['zgubione_ok'] += 1
            return
        s.send("ok")

    def temps(s):
        return f"T:{s.T:.1f} /{s.Tc:.1f} B:{s.B:.1f} /{s.Bc:.1f} T0:{s.T:.1f} /{s.Tc:.1f} @:0 B@:0 P:0.0 A:30.0"

    # ---------- stan ----------
    def flush_rx(s, z_ok=False):
        s.ring.clear()
        while z_ok and s.cmdq:
            s.cmdq.popleft()
            s.send("ok")
        while True:
            try:
                s.rx.get_nowait()
                if z_ok:
                    s.send("ok")
            except queue.Empty:
                return

    def reset(s):
        with s.lock:
            s.stat['resety'] += 1
            s.last_n = 0
            s.autoreport = 0
            s.pauza = False
            s.zapis = None
            s.sd = None
            s.wybrany = None
            s.Tc = s.Bc = 0.0
            s.flush_rx()
            s.cmdq.clear()
            s.lin.clear()
            s.komentarz = False
            with s.drut_lock:
                s.drut.clear()
            s.boot_do = time.time() + 0.8

        def powitanie():
            time.sleep(0.85)
            s.send("start")
            s.send("echo: 3.14.1-8237")
            s.send("echo: Free Memory: 2390  PlannerBufferBytes: 1392")

        threading.Thread(target=powitanie, daemon=True).start()

    # ---------- wejście ----------
    def odbieraj(s, conn):
        buf = b""
        while True:
            try:
                d = conn.recv(4096)
            except OSError:
                break
            if not d:
                break
            if getattr(s.a, 'uart', 0):
                if not s.wlaczona or time.time() < s.boot_do:
                    continue
                for k in (b";C32u2_RMD", b";C32u2_RME"):
                    if k in d:
                        s.c32(k.decode())
                with s.drut_lock:
                    s.drut += d
                continue
            buf += d
            while b"\n" in buf:
                l, buf = buf.split(b"\n", 1)
                l = l.decode(errors="replace").strip()
                if not s.wlaczona or time.time() < s.boot_do:
                    continue
                if l.startswith(";C32u2_"):
                    s.c32(l)
                    continue
                s.rx.put(l)
        with s.lock:
            if s.conn is conn:
                s.conn = None

    def c32(s, l):
        if l == ";C32u2_RMD":
            s.reset_wylaczony = True
        elif l == ";C32u2_RME":
            s.reset_wylaczony = False

    def petla(s):
        while True:
            l = s.rx.get()
            if not s.wlaczona:
                continue
            try:
                s.przetworz(l)
            except Exception as e:  # noqa
                s.send(f"echo:sym wyjatek {e!r}")

    # ---------- tryb UART ----------
    def znieksztalc(s, b):
        """Linia szeregowa: zakłócenia (p_bajt) i deterministyczny „fragment” do testów."""
        if s.fragment_przy and b == 0x2A and s.linii_drutem + 1 == s.fragment_przy:
            s.fragment_przy = 0
            s.wstrzymaj_drut = True   # reszta linii dojdzie dopiero po obsłużeniu błędu (jak przy zakłóceniu w locie)
            return 0x0A
        if b == 0x0A:
            s.linii_drutem += 1
        p = s.a.p_bajt
        if p and random.random() < p:
            s.stat['bledy_uart'] += 1
            r = random.random()
            if r < 0.4:
                return None                     # błąd ramki: znak odrzucony (MarlinSerial checkRx)
            if r < 0.7:
                return 0x0A                     # zakłócenie dało koniec linii
            return random.randint(0x20, 0x7E)   # inny znak
        return b

    def petla_drut(s):
        """Bajty z „drutu” do bufora RX w tempie s.a.bod (10 bitów na bajt); pełny bufor gubi znaki jak AVR."""
        t = time.perf_counter()
        while True:
            time.sleep(0.001)
            teraz = time.perf_counter()
            if not getattr(s.a, 'uart', 0):
                t = teraz
                continue
            ile = int((teraz - t) * s.a.bod / 10)
            if ile <= 0:
                continue
            with s.drut_lock:
                if not s.drut:
                    t = teraz
                    continue
                kaw = bytes(s.drut[:ile])
                del s.drut[:ile]
            t += len(kaw) * 10 / s.a.bod
            for i, b in enumerate(kaw):
                b = s.znieksztalc(b)
                if b is not None:
                    if len(s.ring) >= 127:
                        s.stat['zgubione_rx'] += 1
                    else:
                        s.ring.append(b)
                        if len(s.ring) > s.stat['max_ring']:
                            s.stat['max_ring'] = len(s.ring)
                    if b == 0x0A and s.wtracenie and s.linii_drutem >= s.wtracenie_przy:
                        for c in s.wtracenie:
                            if len(s.ring) < 127:
                                s.ring.append(c)
                        s.wtracenie = b""
                if s.wstrzymaj_drut:
                    s.wstrzymaj_drut = False
                    with s.drut_lock:
                        s.drut[0:0] = kaw[i + 1:]
                    time.sleep(0.015)
                    t = time.perf_counter()
                    break

    def err_uart(s, msg):
        s.stat['bledy_linii'] += 1
        s.ring.clear()   # FlushSerialRequestResend: MYSERIAL.flush()
        s.send("Error:" + msg)
        s.send(f"Resend: {s.last_n + 1}")
        s.send("ok")

    def przyjmij_uart(s, linia):
        """Koniec linii w get_command: numer, suma, kolejka. False = błąd (bufor RX wyczyszczony)."""
        n = -1
        if linia.startswith('N'):
            i = 1
            if i < len(linia) and linia[i] in '+-':
                i += 1
            while i < len(linia) and linia[i].isdigit():
                i += 1
            n = int(linia[1:i]) if linia[1:i].lstrip('+-').isdigit() else 0
            start = linia[i:].lstrip(' ')
            if n != s.last_n + 1 and not start.startswith('M110'):
                s.err_uart(f"Line Number is not Last Line Number+1, Last Line: {s.last_n}")
                return False
            if '*' not in start:
                s.err_uart(f"No Checksum with line number, Last Line: {s.last_n}")
                return False
            gw = linia.index('*')
            cs = 0
            for ch in linia[:gw].encode('latin-1'):
                cs ^= ch
            cyfry = ''
            for ch in linia[gw + 1:]:
                if not ch.isdigit():
                    break
                cyfry += ch
            if (int(cyfry) if cyfry else 0) != cs:
                s.stat['bledy_cs'] += 1
                s.err_uart(f"checksum mismatch, Last Line: {s.last_n}")
                return False
            cmd = start[:start.index('*')]
        else:
            cmd = linia.lstrip(' ')
            if '*' in cmd:
                s.err_uart(f"No Line Number with checksum, Last Line: {s.last_n}")
                return False
        if n < 0 and s.zapis is not None:
            s.stat['bez_numeru_w_zapisie'] += 1
        s.cmdq.append((cmd, n >= 0))
        if n >= 0:
            s.last_n = n
        return True

    def get_command(s):
        if len(s.cmdq) >= 4:
            return
        if len(s.ring) == 127:
            s.ring.clear()
            s.stat['full_rx'] += 1
            s.send("Full RX Buffer")
        while s.ring and len(s.cmdq) < 4:
            c = s.ring.popleft()
            if c >= 0x80:
                continue
            if c in (0x0A, 0x0D) or len(s.lin) >= 95:
                if not s.lin:
                    s.komentarz = False
                    return
                linia = s.lin.decode('latin-1')
                s.lin.clear()
                if not s.komentarz and not s.przyjmij_uart(linia):
                    return
            else:
                if c == 0x3B:
                    s.komentarz = True
                if not s.komentarz:
                    s.lin.append(c)

    def wykonaj_uart(s, cmd, numerowana):
        if s.zapis is not None:
            if 'M29' in cmd:
                s.karta[s.zapis[0]] = s.zapis[1]
                s.zapis = None
                s.send("Done saving file.")
                return
            s.zapis[1].append(cmd)
            # karta: blok 512 B zapisywany, gdy się zapełni; czasem dłuższy przestój
            przed = s.zapis_bajty // 512
            s.zapis_bajty += len(cmd) + 2
            if s.zapis_bajty // 512 != przed and s.a.sd_blok:
                time.sleep(s.a.sd_blok)
            if s.przestoj:
                time.sleep(s.przestoj)
                s.przestoj = 0.0
                s.stat['przestoje'] += 1
            elif s.a.p_przestoj and random.random() < s.a.p_przestoj:
                time.sleep(s.a.czas_przestoju)
                s.stat['przestoje'] += 1
            s.send("ok")
            return
        if cmd.startswith('M110'):
            for p in cmd.split()[1:]:
                if p.startswith('N'):
                    s.last_n = int(p[1:])
        if cmd.startswith('M28'):
            s.zapis_bajty = 0
        s.wykonaj(cmd, numerowana)

    def petla_uart(s):
        while True:
            if not getattr(s.a, 'uart', 0) or not s.wlaczona:
                time.sleep(0.01)
                continue
            s.get_command()
            if s.cmdq:
                cmd, num = s.cmdq.popleft()
                try:
                    s.wykonaj_uart(cmd, num)
                except Exception as e:  # noqa
                    s.send(f"echo:sym wyjatek {e!r}")
            else:
                time.sleep(s.a.czas_petli)

    def err(s, msg):
        s.flush_rx()
        s.send("Error:" + msg)
        s.send(f"Resend: {s.last_n + 1}")
        s.send("ok")

    def przetworz(s, line):
        if not line:
            return
        if line.startswith(';'):
            return
        numerowana = False
        if line.startswith('N'):
            sp = line.find(' ')
            if '*' not in line:
                s.err(f"No Checksum with line number, Last Line: {s.last_n}")
                return
            # jak cmdqueue.cpp: suma za pierwszą „*”, czytana strtol (do pierwszej nie-cyfry), polecenie obcięte na „*”
            gw = line.index('*')
            body = line[:gw]
            cyfry = ''
            for ch in line[gw + 1:]:
                if not ch.isdigit():
                    break
                cyfry += ch
            n = int(line[1:sp])
            cmd = body[sp + 1:].strip()
            m110 = cmd.startswith('M110')
            if not m110 and n != s.last_n + 1:
                s.err(f"Line Number is not Last Line Number+1, Last Line: {s.last_n}")
                return
            if (int(cyfry) if cyfry else 0) != xor(body) or (not m110 and random.random() < s.a.p_cs):
                s.stat['bledy_cs'] += 1
                s.err(f"checksum mismatch, Last Line: {s.last_n}")
                return
            s.last_n = n
            if m110:
                for p in cmd.split()[1:]:
                    if p.startswith('N'):
                        s.last_n = int(p[1:])
            numerowana = True
        else:
            cmd = line
        if s.zapis is not None:
            if 'M29' in cmd:
                s.karta[s.zapis[0]] = s.zapis[1]
                s.zapis = None
                s.send("Done saving file.")   # bez „ok” — tak jak Prusa-Firmware 3.14.1
                return
            s.zapis[1].append(cmd)
            time.sleep(s.a.czas_zapisu)
            s.ok(zgubialne=numerowana)
            return
        s.wykonaj(cmd, numerowana)

    def busy(s, czas, tekst="processing"):
        koniec = time.time() + czas
        while time.time() < koniec and s.wlaczona:
            s.send("echo:busy: " + tekst)
            time.sleep(min(0.5, max(0.0, koniec - time.time())))

    def wykonaj(s, cmd, numerowana):
        s.stat['linie'] += 1
        s.wykonane.append(cmd)
        f = cmd.split()
        kod = f[0].upper()
        par = {}
        for x in f[1:]:
            if x and x[0].isalpha():
                par[x[0].upper()] = x[1:]
        if kod == 'M115' and not par:
            s.send("FIRMWARE_NAME:Prusa-Firmware 3.14.1 based on Marlin FIRMWARE_URL:https://github.com/prusa3d/Prusa-Firmware "
                   "PROTOCOL_VERSION:1.0 MACHINE_TYPE:Prusa i3 MK3S EXTRUDER_COUNT:1 UUID:00000000-0000-0000-0000-000000000000")
            s.send("Cap:AUTOREPORT_TEMP:1")
            s.send("Cap:EXTENDED_M20:1")
        elif kod == 'M155':
            s.autoreport = int(float(par.get('S', '0')))
        elif kod == 'M105':
            s.send("ok " + s.temps())
            return
        elif kod in ('M104', 'M109'):
            s.Tc = float(par.get('S', s.Tc))
            if kod == 'M109':
                while abs(s.T - s.Tc) > 1 and s.wlaczona:
                    s.T += max(-15, min(15, s.Tc - s.T))
                    s.send(f"T:{s.T:.1f} E:0 W:?")
                    time.sleep(0.1)
            else:
                s.T = s.Tc if s.Tc > 0 else 22.0
        elif kod in ('M140', 'M190'):
            s.Bc = float(par.get('S', s.Bc))
            if kod == 'M190':
                s.busy(0.6)
            s.B = s.Bc if s.Bc > 0 else 21.0
        elif kod in ('G28', 'G29', 'G80'):
            s.busy(s.a.czas_g28)
        elif kod == 'M600':
            s.send("//action:paused")
            s.busy(1.5, "paused for user")
            s.send("//action:resumed")
        elif kod == 'M601':
            if not s.pauza:
                s.pauza = True
                if s.sd:
                    s.sd['pauza'] = True
                s.send("//action:paused")
        elif kod == 'M602':
            if s.pauza:
                s.busy(0.5)
                s.pauza = False
                if s.sd:
                    s.sd['pauza'] = False
                s.send("//action:resumed")
        elif kod == 'M603':
            s.stop_druku()
        elif kod == 'M27':
            if s.sd and s.sd['pauza']:
                s.send("SD print paused")
            elif s.sd:
                s.send(s.sd['nazwa'])
                s.send(f"SD printing byte {s.sd['poz']}/{s.sd['rozmiar']}")
            else:
                s.send("Not SD printing")
        elif kod == 'M73' and not par:
            if s.sd:
                p = int(100 * s.sd['poz'] / max(1, s.sd['rozmiar']))
                s.send(f"NORMAL MODE: Percent done: {p}; print time remaining in mins: {max(0, 10 - p // 10)}; Change in mins: -1")
                s.send(f"SILENT MODE: Percent done: {p}; print time remaining in mins: {max(0, 12 - p // 10)}; Change in mins: -1")
            else:
                s.send("NORMAL MODE: Percent done: -1; print time remaining in mins: -1; Change in mins: -1")
        elif kod == 'M20':
            s.send("Begin file list")
            for n, ls in s.karta.items():
                linia = f"{n} {sum(len(x) + 2 for x in ls)}"
                fat, dl = s.karta_fat.get(n, (0x28210800, n))
                if 'T' in par:
                    linia += f" {fat:#x}"
                if 'L' in par:
                    linia += f' "{dl}"'
                s.send(linia)
            s.send("End file list")
        elif kod == 'M28':
            n = cmd[3:].strip().upper()
            if s.a.bez_karty:
                s.send(f"open failed, File: {n}.")
            else:
                s.zapis = (n, [])
                s.send(f"Writing to file: {n}")
        elif kod == 'M23':
            n = cmd[3:].strip().upper()
            if n in s.karta:
                s.wybrany = n
                s.send(f"File opened: {n} Size: {sum(len(x) + 2 for x in s.karta[n])}")
                s.send("File selected")
            else:
                s.send(f"open failed, File: {n}.")
        elif kod == 'M24':
            if s.sd and s.sd['pauza']:
                s.sd['pauza'] = False
            elif s.wybrany:
                s.start_sd(s.wybrany)
        elif kod == 'M30':
            n = cmd[3:].strip().upper()
            s.karta_fat.pop(n, None)
            if n in s.karta:
                s.usuniete[n + "#" + str(len(s.usuniete))] = s.karta[n]
            if s.karta.pop(n, None) is not None:
                s.send(f"File deleted:{n}")
        elif kod in ('G0', 'G1'):
            if s.a.czas_ruchu:
                time.sleep(s.a.czas_ruchu)
        s.ok(zgubialne=numerowana and kod not in ('M110',))

    def stop_druku(s):
        s.send("//action:cancel")
        s.flush_rx(z_ok=True)  # cmdqueue_reset: ok dla każdej usuniętej linii
        s.sd = None
        s.pauza = False

    def start_sd(s, n):
        ls = s.karta[n]
        s.sd = dict(nazwa=n, linie=ls, i=0, poz=0, rozmiar=sum(len(x) + 2 for x in ls), pauza=False)

    def petla_sd(s):
        while True:
            sd = s.sd
            if sd is None or sd['pauza'] or not s.wlaczona:
                time.sleep(0.05)
                continue
            if sd['i'] >= len(sd['linie']):
                s.sd = None
                s.send("Done printing file")
                continue
            l = sd['linie'][sd['i']]
            sd['i'] += 1
            sd['poz'] += len(l) + 2
            s.sd_wykonane.append(l)
            time.sleep(1.0 / s.a.sd_lps)

    def petla_autoraport(s):
        while True:
            time.sleep(s.autoreport if s.autoreport else 0.5)
            if s.autoreport and s.wlaczona:
                s.send(s.temps())

    def nasluch(s):
        srv = socket.socket()
        srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        srv.bind(("127.0.0.1", s.a.port))
        srv.listen(2)
        while True:
            c, _ = srv.accept()
            c.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
            with s.lock:
                if s.conn:
                    try:
                        s.conn.close()
                    except OSError:
                        pass
                s.conn = c
                s.stat['polaczenia'] += 1
            if not s.reset_wylaczony:
                s.reset()
            threading.Thread(target=s.odbieraj, args=(c,), daemon=True).start()

    def sterowanie(s):
        u = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        u.bind(("127.0.0.1", s.a.sterowanie))
        while True:
            d, adr = u.recvfrom(4096)
            f = d.decode().strip().split(" ", 1)
            k = f[0]
            arg = f[1] if len(f) > 1 else ""
            odp = "ok"
            if k == "lcd_pauza":
                s.send("//action:pause")
            elif k == "lcd_wznow":
                s.send("//action:resume")
            elif k == "lcd_stop":
                s.stop_druku()
            elif k == "restart":
                s.reset()
            elif k == "wylacz":
                s.wlaczona = False
                s.sd = None
            elif k == "wlacz":
                s.wlaczona = True
                s.reset()
            elif k == "sd_lcd_start":
                s.start_sd(arg.upper())
            elif k == "wyczysc":
                s.wykonane.clear()
                s.sd_wykonane.clear()
            elif k == "zrzut":
                with open(arg, "w", encoding="utf-8") as fh:
                    json.dump(dict(wykonane=s.wykonane, sd_wykonane=s.sd_wykonane, karta=s.karta, usuniete=s.usuniete, stat=s.stat,
                                   reset_wylaczony=s.reset_wylaczony), fh)
            elif k == "stan":
                odp = json.dumps(dict(stat=s.stat, wykonane=len(s.wykonane), sd_wykonane=len(s.sd_wykonane),
                                      sd=None if not s.sd else dict(nazwa=s.sd['nazwa'], i=s.sd['i'], pauza=s.sd['pauza']),
                                      pauza=s.pauza, karta=list(s.karta), last_n=s.last_n,
                                      reset_wylaczony=s.reset_wylaczony, wlaczona=s.wlaczona))
            elif k == "karta_pc":
                # plik wgrany na kartę komputerem: karta_pc NAZWA.GCO LINIE długa nazwa.gcode
                n, ile, dl = arg.split(" ", 2)
                tm = time.localtime()
                fat = (((tm.tm_year - 1980) << 9 | tm.tm_mon << 5 | tm.tm_mday) << 16) | (tm.tm_hour << 11 | tm.tm_min << 5 | tm.tm_sec // 2)
                s.karta[n.upper()] = ["G1 X1 Y1"] * int(ile)
                s.karta_fat[n.upper()] = (fat, dl)
            elif k == "ustaw":
                kl, w = arg.split()
                setattr(s.a, kl, float(w))
            elif k == "fragment":
                s.fragment_przy = s.linii_drutem + int(arg)
            elif k == "wyczysc_usuniete":
                s.usuniete.clear()
            elif k == "wtracenie":
                ile, tekst = arg.split(" ", 1)
                s.wtracenie_przy = s.linii_drutem + int(ile)
                s.wtracenie = tekst.encode() + b"\n"
            elif k == "przestoj":
                s.przestoj = float(arg)
            elif k == "zeruj_uart":
                for kl in ('full_rx', 'zgubione_rx', 'max_ring', 'bledy_uart', 'bledy_linii', 'bez_numeru_w_zapisie', 'przestoje'):
                    s.stat[kl] = 0
            else:
                odp = "nieznane"
            u.sendto(odp.encode(), adr)

    def uruchom(s):
        for t in (s.petla, s.petla_sd, s.petla_autoraport, s.sterowanie, s.petla_drut, s.petla_uart):
            threading.Thread(target=t, daemon=True).start()
        s.nasluch()


if __name__ == "__main__":
    p = argparse.ArgumentParser()
    p.add_argument("--port", type=int, default=5555)
    p.add_argument("--sterowanie", type=int, default=5556)
    p.add_argument("--p-cs", type=float, default=0.0, help="prawdopodobieństwo błędu sumy kontrolnej")
    p.add_argument("--p-ok", type=float, default=0.0, help="prawdopodobieństwo zgubienia ok")
    p.add_argument("--czas-ruchu", type=float, default=0.0)
    p.add_argument("--czas-zapisu", type=float, default=0.0)
    p.add_argument("--czas-g28", type=float, default=1.5)
    p.add_argument("--sd-lps", type=float, default=2000.0)
    p.add_argument("--bez-resetu", action="store_true")
    p.add_argument("--bez-karty", action="store_true")
    p.add_argument("--uart", type=float, default=0.0, help="1 = port jak w firmware (bufor 127 B, 115200 bodów)")
    p.add_argument("--bod", type=float, default=115200.0)
    p.add_argument("--p-bajt", type=float, default=0.0, help="UART: prawdopodobieństwo zakłócenia bajtu")
    p.add_argument("--sd-blok", type=float, default=0.003, help="UART: czas zapisu bloku 512 B na kartę [s]")
    p.add_argument("--p-przestoj", type=float, default=0.0, help="UART: prawdopodobieństwo przestoju karty na linię")
    p.add_argument("--czas-przestoju", type=float, default=0.15)
    p.add_argument("--czas-petli", type=float, default=0.001, help="UART: reszta pętli głównej (grzanie, LCD) [s]")
    Drukarka(p.parse_args()).uruchom()
