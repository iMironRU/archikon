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

type tokenKey struct{}

// withToken — какой токен пришёл (id в S_ApiTokens или env-<роль>): списку
// токенов он нужен, чтобы отметить «это ваш» (v1.11).
func withToken(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, tokenKey{}, id)
}

func tokenOf(ctx context.Context) string {
	id, _ := ctx.Value(tokenKey{}).(string)
	return id
}
