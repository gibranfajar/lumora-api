# Catatan: lacak paket dengan peta di aplikasi

Catatan untuk nanti. Kode aplikasi di bawah **belum dipasang dan belum diuji**.

## Yang bisa dan yang tidak

Data lacak resi RajaOngkir berisi teks: keterangan, tanggal, jam, dan nama kota.
**Tidak ada koordinat dan tidak ada posisi GPS kurir.** Backend menambahkan koordinat pusat kota\ndari tabel wilayahnya sendiri.

| Tampilan | Bisa? | Butuh |
| --- | --- | --- |
| Riwayat perjalanan (daftar status) | Ya | Tahap 1 |
| Peta perkiraan: titik kota yang sudah dilewati dan kota tujuan | Ya | Tahap 2 |
| Kurir bergerak di peta secara langsung | Tidak dengan RajaOngkir | GPS dari kurir (tahap 3) |

Peta tahap 2 bukan posisi paket yang sebenarnya, jadi beri keterangan "perkiraan lokasi" di aplikasi.

## Endpoint yang sudah ada

`GET /v1/me/orders/{id}/tracking` (login pelanggan, hanya pesanan sendiri):

```json
{"data": {"courierCode": "jne", "courierName": "JNE", "serviceName": "REG", "trackingNumber": "...",
  "shippedAt": "...", "deliveredAt": null, "delivered": false, "status": "ON PROCESS",
  "destination": {"name": "Kota Depok", "lat": -6.394166, "lng": 106.822689},
  "history": [{"description": "...", "date": "2026-12-22", "time": "09:00:00", "city": "DEPOK",
    "lat": -6.394166, "lng": 106.822689}]}}
```

`history` diurutkan dari yang terbaru. Daftar kosong berarti kurir belum mengenal resinya.
`lat` dan `lng` tidak ada bila kotanya tidak dikenal, dan `destination` bisa `null`.

| Galat | Arti | Di aplikasi |
| --- | --- | --- |
| 409 `conflict` | Belum ada nomor resi | Sembunyikan bagian pelacakan |
| 422 `tracking_unsupported` | Kurir tidak bisa dilacak (termasuk **SiCepat**) | Tampilkan resi, minta cek di situs kurir |
| 429, 502, 503 | Batas atau gangguan | Tombol "Coba lagi" |

## Tahap 1: riwayat perjalanan

Di `E-Commerce-App-Lumora/src/app/order/detail-order.tsx`. Kedua hook harus berada **di atas** `if (!order)`.

```tsx
type Tracking = {
  status: string;
  delivered: boolean;
  history: { description: string; date: string; time: string; city: string }[];
};

const [tracking, setTracking] = useState<Tracking>();
const [trackError, setTrackError] = useState("");
useEffect(() => {
  if (!token || !order?.trackingNumber) return;
  setTracking(undefined);
  setTrackError("");
  apiSend<Tracking>("GET", `me/orders/${order.id}/tracking`, { token })
    .then(setTracking, (e) => setTrackError(errorMessage(e)));
}, [token, order?.id, order?.trackingNumber]);
```

Lalu di bawah kartu kurir dan resi:

```tsx
{!!trackError && <Text className="text-xs text-muted">{trackError}</Text>}
{tracking && (
  <Card className="gap-3">
    {tracking.history.length === 0 && <Text className="text-xs text-muted">Belum ada riwayat dari kurir.</Text>}
    {tracking.history.map((e, i) => (
      <View key={`${e.date}-${e.time}-${i}`}>
        <Text className={i === 0 ? "text-sm font-semibold text-ink" : "text-sm text-muted"}>{e.description}</Text>
        <Text className="text-xs text-muted">{[e.date, e.time, e.city].filter(Boolean).join(" · ")}</Text>
      </View>
    ))}
  </Card>
)}
```

`View` diimpor dari `react-native`. Teks tetap sebaiknya dipindah ke i18n.

## Tahap 2: peta perkiraan

### a. Koordinat kota (sudah ada di backend)

Nama kota dari kurir (atau teks dalam kurung siku di keterangan) dicocokkan dengan tabel `regions`.
Yang tidak cocok dibiarkan tanpa koordinat. Ini belum diuji dengan resi asli, jadi periksa dengan beberapa resi
dari tiap kurir sebelum peta ditampilkan ke pelanggan.

Menurut README [sumber datanya](https://github.com/cahyadsn/wilayah), koordinatnya berasal dari Google Maps.
Periksa ketentuannya sebelum dipakai komersial.

### b. Pasang peta di aplikasi

Memakai [react-native-maps](https://docs.expo.dev/versions/latest/sdk/map-view/):

```bash
npx expo install react-native-maps
```

Android butuh Google Maps API key untuk build di luar Expo Go:

1. Di Google Cloud, aktifkan **Maps SDK for Android** dan buat API key.
2. Batasi key ke package `com.lumora.app` dan SHA-1 sertifikat build. Key ini ikut tertanam di APK, jadi pembatasan itu wajib.
3. Tambahkan ke `plugins` di `app.json`:
   ```json
   ["react-native-maps", { "androidGoogleMapsApiKey": "KEY_ANDA" }]
   ```
4. Buat ulang development build. Folder `android/` di repo ini diabaikan git dan dibuat otomatis;
   `npx expo prebuild --clean -p android` menghapus perubahan manual di dalamnya.

`app.json` tidak bisa membaca variabel lingkungan. Bila key tidak ingin ikut git, pakai `app.config.js`.
Di iOS peta bawaannya Apple Maps, tanpa key.

### c. Komponen peta

```tsx
import MapView, { Marker, Polyline } from "react-native-maps";

type Point = { city: string; lat?: number; lng?: number };

type Destination = { name: string; lat: number; lng: number } | null;

export function TrackingMap({ history, destination }: { history: Point[]; destination: Destination }) {
  // history: terbaru di depan; garis digambar dari yang terlama.
  const points = history
    .flatMap((e) => (e.lat == null || e.lng == null ? [] : [{ latitude: e.lat, longitude: e.lng, city: e.city }]))
    .reverse();
  const last = points.at(-1);
  if (!last) return null;
  return (
    <MapView style={{ height: 240 }} initialRegion={{ ...last, latitudeDelta: 2, longitudeDelta: 2 }}>
      <Polyline coordinates={points} strokeWidth={3} />
      <Marker coordinate={last} title={last.city} description="Perkiraan lokasi" />
      {destination && (
        <Marker coordinate={{ latitude: destination.lat, longitude: destination.lng }} title={destination.name} description="Tujuan" pinColor="green" />
      )}
    </MapView>
  );
}
```

Letakkan di atas riwayat: `<TrackingMap history={tracking.history} destination={tracking.destination} />`, dan tambahkan `destination` serta
`lat`/`lng` ke tipe `Tracking` di tahap 1.

## Tahap 3: posisi kurir secara langsung

RajaOngkir tidak cukup. Pilihannya:

- **Kurir instan lewat agregator.** [Biteship](https://biteship.com/id/docs/api/trackings/retrieve) memberi nama, telepon, dan plat pengemudi serta `link` pelacakan milik kurir, tetapi contoh responsnya tidak berisi koordinat. Jadi aplikasi membuka `link` itu (WebView atau browser), bukan menggambar peta sendiri. Hanya berlaku untuk pesanan yang dibuat lewat API Biteship.
- **Kurir toko sendiri.** Aplikasi kurir mengirim GPS berkala ke backend, lalu aplikasi pembeli menggambarnya. Ini pekerjaan terbesar: aplikasi kurir, izin lokasi latar belakang, dan penyimpanan posisi.

Fakta layanan luar di atas diambil dari dokumentasinya pada 22 Desember 2026; periksa lagi saat mau dipakai.
