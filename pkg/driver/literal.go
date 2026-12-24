package driver

import "context"

type literalSQLKey struct{}

// WithLiteralSQL marks a query execution context as carrying rendered literal
// SQL that must not be rescanned for bind parameters.
func WithLiteralSQL(ctx context.Context) context.Context {
	return context.WithValue(ctx, literalSQLKey{}, true)
}

// LiteralSQL reports whether the context requests literal SQL execution.
func LiteralSQL(ctx context.Context) bool {
	literal, _ := ctx.Value(literalSQLKey{}).(bool)

	return literal
}
