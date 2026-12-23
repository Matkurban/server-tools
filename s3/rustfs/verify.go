package rustfs

import "context"

func Check(ctx context.Context, config *Config) error {
	r, err := NewRustFS(ctx, nil, *config)
	if err != nil {
		return err
	}
	return r.initRustFS(ctx)
}
