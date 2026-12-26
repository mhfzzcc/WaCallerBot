<div align="center">

<!-- Animated Waving Gradient Header -->
<img src="https://capsule-render.vercel.app/api?type=waving&color=0:0f172a,50:0ea5e9,100:10b981&height=220§ion=header&text=WaCallerBot%20v6.4.0&fontSize=55&fontColor=ffffff&animation=fadeIn&fontAlignY=38&desc=WhatsApp%20Voice%20%26%20Video%20Call%20Automation%20in%20Go&descAlignY=58&descSize=18" width="100%" />

<!-- Animated Typing SVG -->
<a href="https://github.com/mhfzzcc/WaCallerBot">
  <img src="https://readme-typing-svg.demolab.com?font=Fira+Code&weight=600&size=21&pause=1000&color=10B981¢er=true&vCenter=true&width=650&lines=Powered+by+Go+%2B+Hypermeow+%2B+Meowcaller;Streaming+Video+%26+Voice+Call+Langsung+di+WA!;Auto+YouTubeUltra+Downloader+%26+ElevenLabs+TTS;Support+Termux+%7C+PRoot+%7C+VPS+%7C+Docker+%7C+WSL" alt="Typing SVG" />
</a>

<br/>

<!-- Dynamic Badges -->
<p align="center">
  <a href="https://github.com/mhfzzcc/WaCallerBot"><img src="https://img.shields.io/badge/Version-v6.4.0-10b981?style=for-the-badge&logo=github&logoColor=white" /></a>
  <img src="https://img.shields.io/badge/Language-Go-00ADD8?style=for-the-badge&logo=go&logoColor=white" />
  <img src="https://img.shields.io/badge/WhatsApp-Hypermeow-25D366?style=for-the-badge&logo=whatsapp&logoColor=white" />
  <img src="https://img.shields.io/badge/FFmpeg-Required-007808?style=for-the-badge&logo=ffmpeg&logoColor=white" />
  <img src="https://img.shields.io/badge/Database-SQLite-003B57?style=for-the-badge&logo=sqlite&logoColor=white" />
</p>

<!-- Animated Divider -->
<img src="https://user-images.githubusercontent.com/73097560/115834477-dbab4500-a447-11eb-908a-139a6edaec5c.gif" width="100%" />

</div>

## ✨ Fitur Utama

**WaCallerBot** (`wa-vc-bot`) adalah bot WhatsApp berbasis **Go** yang dirancang ringan, cepat, dan mampu melakukan **Voice Call & Video Call streaming** langsung menggunakan engine `meowcaller` dan `hypermeow`.

* 📞 **Voice & Video Call Streaming**: Mendukung panggilan suara & video (default `30 FPS`, preset audio `clear`) dengan batas media hingga **64 MB**.
* 🎬 **YouTubeUltra Integration**: Pencarian dan konversi media YouTube otomatis (mendukung format `mp4`, `mp3`, `m4a`, `webm`, `av1` hingga kualitas `2160p`/`best`).
* 🗣️ **Text-to-Speech (TTS)**: Terintegrasi dengan `wa-vc-bot/eltts` (batas default 250 karakter/teks, mendukung draft & manajemen sesi Hapgeta).
* 🔐 **Login Fleksibel (Pairing Code & QR)**: Mendukung autentikasi menggunakan **Pairing Code** langsung dari terminal maupun scan **QR Code**.
* 💻 **Cross-Platform System Monitor (`.sysinfo`)**: Deteksi spesifikasi *real-time* (CPU, RAM, Swap, Storage, GPU, Uptime, Baterai, ROM/SoC) untuk **Termux (Android), PRoot Linux, VPS/KVM/Docker, WSL, macOS, dan Windows**.
* 🧹 **Auto Cleanup & Multi-Call Delay**: Membersihkan file sampah otomatis di folder `tmp/` dan mendukung jeda panggilan massal (*multicall*) yang aman.

---

## 🛠️ Arsitektur & Dependensi Utama

| Komponen | Package / Library | Fungsi |
| :--- | :--- | :--- |
| **WA Client** | `github.com/polymorfa/hypermeow` | Koneksi protokol WhatsApp Multi-Device |
| **Call Engine** | `github.com/purpshell/meowcaller` | Streaming audio/video di dalam panggilan WA |
| **Database** | `modernc.org/sqlite` | Penyimpanan sesi lokal (`session.db`) |
| **Logger** | `github.com/rs/zerolog` | Log konsol yang cepat dan rapi |
| **Media Engine** | `ffmpeg` | Transcoding audio & video secara *real-time* |
| **TTS Engine** | `wa-vc-bot/eltts` | Text-to-Speech dengan dukungan draft |

---

## ⚙️ Konfigurasi Environment Variables

Bot ini dapat dikustomisasi tanpa mengubah kode menggunakan *environment variables*:

| Variable | Default | Keterangan |
| :--- | :---: | :--- |
| `MEDIA_DIR` | `media` | Direktori penyimpanan media lokal & `thumb.jpg` |
| `AUDIO_PRESET` | `clear` | Preset kualitas audio panggilan |
| `VIDEO_FPS` | `30` | Frame rate video call (`10` - `60`) |
| `MULTICALL_DELAY` | `8` | Jeda antar panggilan dalam detik (`3` - `60`) |
| `CALLING_TIMEOUT` | `5` | Timeout panggilan dalam detik (`3` - `30`) |
| `TTS_MAX_CHARS` | `250` | Batas maksimal karakter TTS (`0` = tanpa batas) |
| `YU_VIDEO_QUALITY` | `720` | Kualitas default video YouTubeUltra (`144` - `2160` / `best`) |
| `YU_AUDIO_FORMAT` | `m4a` | Format default audio YouTubeUltra (`m4a`, `mp3`, `webm`, dll.) |

---

## 🚀 Instalasi & Cara Menjalankan

### 1. Prasyarat
Pastikan **Go**, **Git**, dan **FFmpeg** sudah terpasang di perangkat kamu.

<details>
<summary><b>📱 Di Termux (Android)</b></summary>

```bash
pkg update && pkg upgrade -y
pkg install golang git ffmpeg -y
