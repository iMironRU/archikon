// Команда archikond — демон инстанса Архикона.
//
// Пока это каркас: открывает файл состояния, приводит схему к текущей версии и
// сообщает режим. API, планировщик и сканеры подключаются следующими шагами.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/archikon/archikon/internal/store"
)

func main() {
	dataDir := flag.String("data", "var", "каталог состояния инстанса")
	flag.Parse()

	if err := run(*dataDir); err != nil {
		log.Fatalf("archikond: %v", err)
	}
}

func run(dataDir string) error {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return fmt.Errorf("создать каталог состояния: %w", err)
	}

	dbPath := filepath.Join(dataDir, "archikon.db")
	db, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	// Режим определяется наличием намерения и ключей (design-doc §6.1):
	// пустая база — чистый инстанс, ему нужен DR-bootstrap, а не passphrase.
	var sources int
	if err := db.QueryRow(`SELECT COUNT(*) FROM R_Sources`).Scan(&sources); err != nil {
		return fmt.Errorf("прочитать состояние: %w", err)
	}
	mode := "RECOVERY"
	if sources > 0 {
		mode = "LOCKED"
	}

	fmt.Printf("archikon: состояние %s, режим %s, источников %d\n", dbPath, mode, sources)
	return nil
}
