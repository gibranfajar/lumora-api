// Package lumora membawa kontrak data (SQL, skema JSON, data contoh) ke dalam binary.
// Berkas dibaca langsung dari Data-Contract-Lumora sehingga tidak ada salinan yang bisa basi.
package lumora

import "embed"

//go:embed Data-Contract-Lumora/database/schema.sql Data-Contract-Lumora/database/load-order.json
//go:embed Data-Contract-Lumora/data/*.json Data-Contract-Lumora/schemas/*.json
var Contract embed.FS

// ContractDir adalah awalan path di dalam Contract.
const ContractDir = "Data-Contract-Lumora/"
