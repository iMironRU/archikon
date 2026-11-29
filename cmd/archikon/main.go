// Command archikon — консоль управления Архиконом: тонкий клиент к локальному API.
//
// Одно и то же ядро на Windows, Linux и macOS: оснастка Windows и трей зовут эти
// же команды, поэтому поведение везде одинаковое (issue #39).
package main

import (
	"os"

	"github.com/archikon/archikon/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
