# Role dan izin

DIHASILKAN oleh `tools/seed.mjs` dari data/staffRoles.json. Backend memeriksa izin di setiap endpoint (bukan hanya menyembunyikan menu).

| Izin               | Super Admin | Manager | Produk & Konten | Gudang | Customer Service | Finance |
| ------------------ | :---------: | :-----: | :-------------: | :----: | :--------------: | :-----: |
| `dashboard.read`   |      ✓      |    ✓    |                 |        |                  |    ✓    |
| `reports.read`     |      ✓      |    ✓    |                 |        |                  |    ✓    |
| `orders.read`      |      ✓      |    ✓    |                 |   ✓    |        ✓         |    ✓    |
| `orders.write`     |      ✓      |    ✓    |                 |   ✓    |                  |         |
| `returns.write`    |      ✓      |    ✓    |                 |        |        ✓         |    ✓    |
| `products.read`    |      ✓      |         |        ✓        |   ✓    |                  |         |
| `products.write`   |      ✓      |         |        ✓        |        |                  |         |
| `inventory.write`  |      ✓      |         |                 |   ✓    |                  |         |
| `customers.read`   |      ✓      |    ✓    |                 |        |        ✓         |         |
| `customers.write`  |      ✓      |         |                 |        |                  |         |
| `reviews.moderate` |      ✓      |         |                 |        |        ✓         |         |
| `support.write`    |      ✓      |         |                 |        |        ✓         |         |
| `promotions.write` |      ✓      |    ✓    |        ✓        |        |                  |         |
| `content.write`    |      ✓      |         |        ✓        |        |                  |         |
| `users.manage`     |      ✓      |         |                 |        |                  |         |
| `settings.manage`  |      ✓      |         |                 |        |                  |         |
| `audit.read`       |      ✓      |    ✓    |                 |        |                  |         |
