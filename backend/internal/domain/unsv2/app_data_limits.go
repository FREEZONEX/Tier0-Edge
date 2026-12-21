package unsv2

import "backend/internal/domain/unsmeta"

const (
	recordDefaultCount = 100000
	recordMaximumCount = 100000
	recordDefaultTotal = 10000
	recordMaximumTotal = 100000
	syncBatchTimeoutMS = 10000
)

// Zero denotes a dimension without an independent declared ceiling. Request
// size, database deadlines and per-query response budgets still apply.
type AppDataLimits struct {
	Transaction struct {
		MaxItems     int `json:"maxItems"`
		MaxBodyBytes int `json:"maxBodyBytes"`
		TimeoutMS    int `json:"timeoutMs"`
	} `json:"transaction"`
	Count      AppDataCountLimits `json:"count"`
	Total      AppDataCountLimits `json:"total"`
	QueryBatch struct {
		MaxQueries int `json:"maxQueries"`
		MaxRows    int `json:"maxRows"`
		MaxBytes   int `json:"maxBytes"`
	} `json:"queryBatch"`
	Get struct {
		MaxIDs int `json:"maxIds"`
	} `json:"get"`
	Subscribe struct {
		MaxCollections int   `json:"maxCollections"`
		MaxRecordIDs   int   `json:"maxRecordIds"`
		HeartbeatMS    int   `json:"heartbeatMs"`
		RetentionMS    int64 `json:"retentionMs"`
	} `json:"subscribe"`
	TTL struct {
		MinSeconds       int `json:"minSeconds"`
		MaxSeconds       int `json:"maxSeconds"`
		MaxPerCollection int `json:"maxPerCollection"`
	} `json:"ttl"`
	Concurrency struct {
		Reads   int `json:"reads"`
		Writes  int `json:"writes"`
		QueueMS int `json:"queueMs"`
	} `json:"concurrency"`
	IdempotencyWindowMS int64 `json:"idempotencyWindowMs"`
}

type AppDataCountLimits struct {
	DefaultMax int `json:"defaultMax"`
	Max        int `json:"max"`
}

func (s *Service) appDataLimits() AppDataLimits {
	var out AppDataLimits
	out.Transaction.MaxItems, out.Transaction.MaxBodyBytes, out.Transaction.TimeoutMS = SyncItems, MaxBodyBytes, syncBatchTimeoutMS
	out.Count = AppDataCountLimits{DefaultMax: recordDefaultCount, Max: recordMaximumCount}
	out.Total = AppDataCountLimits{DefaultMax: recordDefaultTotal, Max: recordMaximumTotal}
	out.Subscribe.MaxCollections, out.Subscribe.MaxRecordIDs = RecordSubscribeMaxCollections, RecordSubscribeMaxRecordIDs
	out.Subscribe.HeartbeatMS, out.Subscribe.RetentionMS = RecordSubscribeMaxWaitMS, RecordSubscribeRetentionMS
	out.TTL.MinSeconds, out.TTL.MaxSeconds, out.TTL.MaxPerCollection = unsmeta.TTLMinSeconds, unsmeta.TTLMaxSeconds, unsmeta.TTLMaxPerCollection
	out.Concurrency.Reads = cap(s.dataWork)
	return out
}
