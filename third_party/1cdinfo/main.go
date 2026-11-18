// archikon-1cdinfo — узнать, что за конфигурация в файловой базе 1С.
//
// Отдельный исполняемый файл, а не пакет внутри Архикона: алгоритм — порт
// info1cd (LGPL-3.0), и такая граница держит лицензию чистой (см. oned/reader.go).
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"archikon-1cdinfo/oned"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "использование: archikon-1cdinfo <путь к 1Cv8.1CD>")
		os.Exit(2)
	}
	info, err := oned.Read(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	out, _ := json.MarshalIndent(info, "", "  ")
	fmt.Println(string(out))
}
