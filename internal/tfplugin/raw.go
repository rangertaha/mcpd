package tfplugin

import "context"

// rawClient is one protocol version's RPCs, with values as msgpack bytes.
type rawClient interface {
	getSchema(ctx context.Context) (*ProviderSchema, Diagnostics, error)
	configure(ctx context.Context, cfg []byte) (Diagnostics, error)
	validateResource(ctx context.Context, typ string, cfg []byte) (Diagnostics, error)
	validateData(ctx context.Context, typ string, cfg []byte) (Diagnostics, error)
	validateProvider(ctx context.Context, cfg []byte) (Diagnostics, error)
	plan(ctx context.Context, typ string, prior, proposed, cfg, priv []byte) (planResp, error)
	apply(ctx context.Context, typ string, prior, planned, cfg, priv []byte) (stateResp, error)
	read(ctx context.Context, typ string, cur, priv []byte) (stateResp, error)
	readData(ctx context.Context, typ string, cfg []byte) (stateResp, error)
	upgrade(ctx context.Context, typ string, version int64, rawJSON []byte) (stateResp, error)
	importState(ctx context.Context, typ, id string) ([]importedResp, Diagnostics, error)
	stop(ctx context.Context) error
}

type planResp struct {
	planned []byte
	replace [][]string
	private []byte
	diags   Diagnostics
}

type stateResp struct {
	state   []byte
	private []byte
	diags   Diagnostics
}

type importedResp struct {
	typ     string
	state   []byte
	private []byte
}
