package usecase

import (
	"crypto/sha256"
	"encoding/binary"

	"github.mpi-internal.com/leboncoin/backend-hiring-assessment/ads/internal/cmd/ads-api/dao"
)

// Version 1 hashes decoded, ordered fields. Lengths are byte counts. Price
// uses the two's-complement bits of the signed number of cents.
func (r ImportAdsRequest) batch() dao.ImportBatch {
	h := sha256.New()
	h.Write([]byte("import-request-v1"))
	number := func(value uint64) {
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], value)
		h.Write(buf[:])
	}
	text := func(s string) { number(uint64(len(s))); h.Write([]byte(s)) }
	number(uint64(len(r.Ads)))
	for _, item := range r.Ads {
		text(item.Title)
		number(uint64(item.PriceCents))
		text(item.PhotoURL)
	}
	b := dao.ImportBatch{Owner: r.OwnerID, Count: len(r.Ads), KeyHash: sha256.Sum256([]byte(r.Key))}
	h.Sum(b.RequestHash[:0])
	return b
}
