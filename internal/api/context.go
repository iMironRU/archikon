package api

import "context"

// Роль вызывающего протаскивается через контекст: обработчикам она нужна для
// аудита, а не для повторной проверки прав — их проверяет middleware.
func withRole(ctx context.Context, role string) context.Context {
	return context.WithValue(ctx, roleKey{}, role)
}

func roleOf(ctx context.Context) string {
	role, _ := ctx.Value(roleKey{}).(string)
	return role
}
