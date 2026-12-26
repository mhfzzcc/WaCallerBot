<div align="center">

```text
██╗    ██╗ █████╗  ██████╗ █████╗ ██╗     ██╗     ███████╗██████╗ ██████╗  ██████╗ ████████╗
██║    ██║██╔══██╗██╔════╝██╔══██╗██║     ██║     ██╔════╝██╔══██╗██╔══██╗██╔═══██╗╚══██╔══╝
██║ █╗ ██║███████║██║     ███████║██║     ██║     █████╗  ██████╔╝██████╔╝██║   ██║   ██║   
██║███╗██║██╔══██║██║     ██╔══██║██║     ██║     ██╔══╝  ██╔══██╗██╔══██╗██║   ██║   ██║   
╚███╔███╔╝██║  ██║╚██████╗██║  ██║███████╗███████╗███████╗██║  ██║██████╔╝╚██████╔╝   ██║   
 ╚══╝╚══╝ ╚═╝  ╚═╝ ╚═════╝╚═╝  ╚═╝╚══════╝╚══════╝╚══════╝╚═╝  ╚═╝╚═════╝  ╚═════╝    ╚═╝   
```

<h3>WhatsApp Voice & Video Call Automation Bot • Built with Go</h3>

<p align="center">
  <a href="https://github.com/mhfzzcc/WaCallerBot">
    <img src="https://img.shields.io/badge/VERSION-v6.4.0-10b981?style=for-the-badge&logo=github&logoColor=white" alt="Version" />
  </a>
  <img src="https://img.shields.io/badge/LANGUAGE-GO-00ADD8?style=for-the-badge&logo=go&logoColor=white" alt="Go" />
  <img src="https://img.shields.io/badge/WHATSAPP-HYPERMEOW-25D366?style=for-the-badge&logo=whatsapp&logoColor=white" alt="Hypermeow" />
  <img src="https://img.shields.io/badge/ENGINE-MEOWCALLER-0ea5e9?style=for-the-badge&logo=webrtc&logoColor=white" alt="Meowcaller" />
  <img src="https://img.shields.io/badge/FFMPEG-REQUIRED-007808?style=for-the-badge&logo=ffmpeg&logoColor=white" alt="FFmpeg" />
  <img src="https://img.shields.io/badge/DATABASE-SQLITE-003B57?style=for-the-badge&logo=sqlite&logoColor=white" alt="SQLite" />
</p>

<p align="center">
  <a href="#-fitur-utama">Fitur</a> •
  <a href="#-arsitektur-sistem">Arsitektur</a> •
  <a href="#-instalasi-lengkap">Instalasi</a> •
  <a href="#-cara-penggunaan">Penggunaan</a> •
  <a href="#-konfigurasi-env">Konfigurasi</a> •
  <a href="#-troubleshooting">Troubleshooting</a>
</p>

</div>

---

## ✨ Fitur Utama

**WaCallerBot** (`wa-vc-bot`) adalah bot WhatsApp berbasis **Go** yang dirancang ringan, stabil, dan cepat untuk melakukan **Voice Call & Video Call streaming** langsung menggunakan `hypermeow` dan `meowcaller`.

* 📞 **Voice & Video Call Streaming**: Mendukung panggilan suara & video (default `30 FPS`, preset audio `clear`) dengan batas ukuran media reply hingga **64 MB**.
* 🎬 **YouTubeUltra Downloader**: Pencarian & konversi media YouTube langsung dari bot (mendukung format `mp4`, `mp4-fast`, `mp3`, `m4a`, `webm`, `av1`, `video-only` dengan resolusi `144p` hingga `2160p`/`best`).
* 🗣️ **Text-to-Speech (TTS) & Hapgeta Sessions**: Terintegrasi dengan `wa-vc-bot/eltts` (batas default `250` karakter/teks, penyimpanan draft maksimal `20` item selama `30` menit, dan manajemen sesi multi-akun via terminal).
* 🔐 **Dual Login Mode**: Mendukung autentikasi WhatsApp menggunakan **Pairing Code** (nomor telepon) maupun **QR Code**.
* 💻 **Cross-Platform System Monitor (`.sysinfo`)**: Mendeteksi spesifikasi host secara otomatis dan *real-time* (CPU, Freq, RAM, Swap, Storage, GPU, Uptime, Baterai, SoC, ROM Android/HyperOS/MIUI/One UI) di:
  * **Termux (Android)** & **PRoot Linux (Android)**
  * **VPS / VM** (KVM, QEMU, Proxmox, VMware, DigitalOcean, Vultr, Linode, Hetzner, AWS, GCP, Oracle, dll.)
  * **Docker / Container**, **WSL (Windows)**, **macOS**, dan **Windows**.
* 🧹 **Auto Cleanup & Multi-Call Protection**: Otomatis membersihkan file sampah di folder `tmp/` saat startup dan menyediakan jeda panggilan massal (`MULTICALL_DELAY`).

---

## 🏗️ Arsitektur Sistem

```mermaid
flowchart LR
    U[User / Owner WA] -->|Command .menu / .sysinfo| WA[WhatsApp Hypermeow]
    WA --> B[Bot Controller Go]
    B --> DB[(SQLite session.db)]
    B --> C[Meowcaller Engine]
    B --> YU[YouTubeUltra API]
    B --> TTS[eltts / Hapgeta]
    YU --> FF[FFmpeg Transcoder]
    TTS --> FF
    FF -->|Audio / Video Stream| C
    C -->|Voice / Video Call| T[Target WA]
```

### Dependensi Utama

| Komponen | Package / Tool | Kegunaan |
| :--- | :--- | :--- |
| **WA Client** | `github.com/polymorfa/hypermeow` | Koneksi protokol WhatsApp Multi-Device |
| **Call Engine** | `github.com/purpshell/meowcaller` | Streaming audio/video di dalam panggilan WA |
| **Database** | `modernc.org/sqlite` | Penyimpanan sesi WhatsApp (`session.db`) |
| **Logger** | `github.com/rs/zerolog` | Log konsol terstruktur & ringan |
| **Media Engine** | `ffmpeg` | Transcoding audio & video secara *real-time* |
| **TTS Engine** | `wa-vc-bot/eltts` | Text-to-Speech & manajemen draft |

---

## 🚀 Instalasi Lengkap

Pastikan **Go**, **Git**, dan **FFmpeg** sudah terpasang di perangkat kamu.

<details open>
<summary><b>📱 1. Termux (Android)</b></summary>

```bash
# Update repository & package
pkg update && pkg upgrade -y

# Install Go, Git, dan FFmpeg
pkg install golang git ffmpeg -y

# Clone repositori
git clone [https://github.com/mhfzzcc/WaCallerBot.git](https://github.com/mhfzzcc/WaCallerBot.git)
cd WaCallerBot

# Download semua modul Go
go mod tidy

# Jalankan bot
go run .
```

> **Opsional (Baterai Info di Termux):** Install `pkg install termux-api -y` agar `.sysinfo` bisa membaca persentase baterai.

</details>

<details>
<summary><b>🐧 2. VPS / Linux (Ubuntu / Debian)</b></summary>

```bash
# Update & install dependensi
sudo apt update && sudo apt upgrade -y
sudo apt install golang-go git ffmpeg -y

# Clone repositori
git clone [https://github.com/mhfzzcc/WaCallerBot.git](https://github.com/mhfzzcc/WaCallerBot.git)
cd WaCallerBot

# Download dependensi & build binary
go mod tidy
go build -o wa-vc-bot .

# Jalankan bot
./wa-vc-bot
```

</details>

<details>
<summary><b>🪟 3. Windows (PowerShell)</b></summary>

```powershell
# Pastikan Go, Git, dan FFmpeg sudah ada di PATH
git clone [https://github.com/mhfzzcc/WaCallerBot.git](https://github.com/mhfzzcc/WaCallerBot.git)
cd WaCallerBot
go mod tidy
go run .
```

</details>

---

## 📖 Cara Penggunaan

### 1. Login Pertama Kali (Pairing Code / QR)
Saat `session.db` belum ada, terminal akan menampilkan prompt:
```text
Masukkan nomor WA bot (contoh 62812xxx, atau ketik qr):
```
* **Pairing Code (Direkomendasikan):** Ketik nomor WhatsApp bot dengan kode negara (contoh: `6281234567890`), lalu masukkan kode yang muncul di **WhatsApp → Perangkat Tertaut → Tautkan dengan nomor telepon**.
* **QR Code:** Ketik `qr` atau langsung tekan **Enter**, lalu scan QR string yang muncul.

### 2. Perintah Dasar di WhatsApp
Prefix default bot adalah **`.` (titik)**:
* `.menu` — Menampilkan daftar lengkap perintah bot (otomatis memakai `media/thumb.jpg` jika tersedia).
* `.sysinfo` — Menampilkan spesifikasi lengkap perangkat/server tempat bot berjalan.

### 3. Manajemen Sesi Hapgeta / TTS dari Terminal (CMD)
Saat bot sedang berjalan, kamu bisa mengetik perintah langsung di terminal:
* `auto` — Mencoba otomatis konfigurasi/refresh sesi.
* `login email pass` — Login akun Hapgeta langsung dari terminal.
* `token:userId` — Menambahkan sesi menggunakan token dan user ID secara manual.

### 4. Menambahkan Owner
Masukkan nomor WhatsApp owner (satu nomor per baris, format kode negara seperti `62812xxx`) ke dalam file `owners.txt`.

### 5. Menjalankan di Background (Linux / VPS / Termux)
Agar bot tetap hidup meski terminal ditutup:
```bash
# Menggunakan nohup
nohup ./wa-vc-bot > bot.log 2>&1 &

# Atau menggunakan PM2 (jika terpasang)
pm2 start ./wa-vc-bot --name "wa-vc-bot"
pm2 logs wa-vc-bot
```

---

## ⚙️ Konfigurasi ENV

Kamu bisa mengatur performa bot menggunakan *environment variables* sebelum menjalankan perintah `go run .` atau `./wa-vc-bot`:

| Variable | Default | Rentang / Nilai | Keterangan |
| :--- | :---: | :---: | :--- |
| `MEDIA_DIR` | `media` | Path folder | Lokasi penyimpanan media lokal & `thumb.jpg` |
| `AUDIO_PRESET` | `clear` | String | Preset kualitas audio panggilan |
| `VIDEO_FPS` | `30` | `10` – `60` | Frame rate video call |
| `MULTICALL_DELAY` | `8` | `3` – `60` detik | Jeda antar panggilan massal |
| `CALLING_TIMEOUT` | `5` | `3` – `30` detik | Batas waktu tunggu panggilan |
| `TTS_MAX_CHARS` | `250` | `0` – `100000` | Maks karakter per TTS (`0` = tanpa batas lokal) |
| `YU_VIDEO_QUALITY` | `720` | `144`–`2160` / `best` | Kualitas default video YouTubeUltra |
| `YU_AUDIO_FORMAT` | `m4a` | `m4a`, `mp3`, `webm`, dll. | Format default audio YouTubeUltra |

**Contoh menjalankan dengan custom ENV:**
```bash
VIDEO_FPS=24 AUDIO_PRESET=clear MULTICALL_DELAY=10 YU_VIDEO_QUALITY=480 go run .
```

---

## 📂 Struktur File & Folder

```text
WaCallerBot/
├── session.db              # Database SQLite sesi login WhatsApp (jangan di-push ke GitHub!)
├── owners.txt              # Daftar nomor owner bot
├── hapgeta_sessions.json   # Penyimpanan sesi TTS / Hapgeta (jangan di-push ke GitHub!)
├── media/
│   └── thumb.jpg           # Thumbnail default untuk pesan .menu
└── tmp/                    # File sementara audio/video (dibersihkan otomatis saat restart)
```

---

## 🔧 Troubleshooting

<details>
<summary><b>1. Muncul warning <code>Tool belum terdeteksi di PATH: ffmpeg</code></b></summary>
FFmpeg belum terinstall atau belum masuk ke environment <code>PATH</code>. Install dengan <code>pkg install ffmpeg</code> (Termux) atau <code>sudo apt install ffmpeg</code> (Ubuntu/Debian).
</details>

<details>
<summary><b>2. Gagal login / session error saat startup</b></summary>
Hapus file <code>session.db</code> lama lalu jalankan ulang bot untuk melakukan Pairing Code / scan QR baru.
</details>

<details>
<summary><b>3. Video call patah-patah di HP / VPS spesifikasi rendah</b></summary>
Turunkan FPS dan kualitas video dengan menjalankan:
<pre><code>VIDEO_FPS=15 YU_VIDEO_QUALITY=480 go run .</code></pre>
</details>

---

<div align="center">

**Dibuat oleh [@mhfzzcc](https://github.com/mhfzzcc)**  
<sub>Kalau script ini membantu, jangan lupa kasih ⭐ Star di repositori ini!</sub>

</div>
