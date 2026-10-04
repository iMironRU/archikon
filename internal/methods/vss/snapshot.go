package vss

import (
	"context"
	"errors"
)

// ErrSnapshotsUnavailable — снимки тома на этой машине снять нельзя.
var ErrSnapshotsUnavailable = errors.New("теневое копирование недоступно")

// Snapshotter снимает снимок тома. Стратегия читает базу только из снимка:
// живой каталог под пользователями меняется на ходу, а снимок — нет (инв. 17).
//
// Интерфейс, а не прямой вызов VSS, — чтобы логику копии проверять тестами на
// любой машине, а работу с томом держать в одном платформенном файле.
type Snapshotter interface {
	// Check отвечает, можно ли здесь снимать снимки (платформа, права).
	// Причина отказа уходит оператору — она обязана быть внятной.
	Check() error
	// Snapshot снимает снимок тома, на котором лежит dir.
	Snapshot(ctx context.Context, dir string) (Snapshot, error)
}

// Snapshot — снятый снимок.
type Snapshot interface {
	// Path — где каталог, переданный в Snapshot, лежит внутри снимка.
	Path() string
	// Release освобождает снимок. Повторный вызов безопасен.
	Release() error
}
