-- Penyedia ongkir berpindah dari RajaOngkir ke Biteship; cache tidak lagi terikat nama penyedia.
ALTER TABLE rajaongkir_cache RENAME TO shipping_cache;
