package unsv2

import (
	"context"
	"sync"

	"gorm.io/gorm"
)

// Match PostgreSQL now(): transaction start time, never an application clock.
const transactionNowSQL = "floor(extract(epoch from transaction_timestamp()) * 1000)::bigint"

type transactionTimeKey struct{}
type transactionTimeSnapshot struct {
	pool         gorm.ConnPool
	once         sync.Once
	milliseconds int64
	err          error
}

// Each actual transaction owns a lazy snapshot bound to its database connection.
func withTransactionTime(tx *gorm.DB) *gorm.DB {
	return tx.WithContext(context.WithValue(tx.Statement.Context, transactionTimeKey{}, &transactionTimeSnapshot{pool: tx.Statement.ConnPool}))
}

func readTransactionTime(tx *gorm.DB) (int64, error) {
	if snapshot, ok := tx.Statement.Context.Value(transactionTimeKey{}).(*transactionTimeSnapshot); ok && snapshot.pool == tx.Statement.ConnPool {
		snapshot.once.Do(func() {
			snapshot.err = tx.Raw("SELECT " + transactionNowSQL).Scan(&snapshot.milliseconds).Error
		})
		return snapshot.milliseconds, snapshot.err
	}
	var milliseconds int64
	err := tx.Raw("SELECT " + transactionNowSQL).Scan(&milliseconds).Error
	return milliseconds, err
}

func resultTransactionTime(tx *gorm.DB, result Result) (Result, error) {
	milliseconds, err := readTransactionTime(tx)
	if err != nil {
		return result, err
	}
	result.TransactionTime = &milliseconds
	return result, nil
}
