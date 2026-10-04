//go:build !windows

package vss

// assertNotInUse: вне Windows открытый файл переносу не мешает, а надёжного
// способа узнать, держит ли его клиент 1С, нет. Защита — блокировки самой
// платформы; восстановление поверх открытой базы — забота оператора.
func assertNotInUse(string) error { return nil }
