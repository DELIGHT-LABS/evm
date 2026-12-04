package keeper

import (
	"encoding/json"

	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/native"
	ethparams "github.com/ethereum/go-ethereum/params"

	"github.com/cosmos/evm/x/vm/tracer/prestate"
)

type queryTracerFactory struct {
	context         *tracers.Context
	chainConfig     *ethparams.ChainConfig
	observePrestate bool
	prestateTargets []prestate.Target
}

func (f *queryTracerFactory) newTracer(name string, config json.RawMessage) (*tracers.Tracer, error) {
	if name == "muxTracer" {
		return f.newMux(config)
	}
	tracer, err := tracers.DefaultDirectory.New(name, f.context, config, f.chainConfig)
	if err != nil {
		return nil, err
	}
	switch name {
	case "callTracerLegacy":
		finalizeLegacyCallTrace(tracer)
	case "prestateTracer":
		if f.observePrestate && len(config) > 0 {
			var options native.PrestateTracerConfig
			if err := json.Unmarshal(config, &options); err != nil {
				return nil, err
			}
			if options.DiffMode {
				f.prestateTargets = append(f.prestateTargets, prestate.Target{Tracer: tracer, Options: options})
			}
		}
	}
	return tracer, nil
}

func (f *queryTracerFactory) newMux(config json.RawMessage) (*tracers.Tracer, error) {
	// Mirror the directory's empty-config default. Let geth compose the
	// children so hook forwarding, result keys and Stop stay native.
	if len(config) == 0 {
		config = json.RawMessage("{}")
	}
	var configs map[string]json.RawMessage
	if err := json.Unmarshal(config, &configs); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(configs))
	children := make([]*tracers.Tracer, 0, len(configs))
	for name, config := range configs {
		child, err := f.newTracer(name, config)
		if err != nil {
			return nil, err
		}
		names = append(names, name)
		children = append(children, child)
	}
	return native.NewMuxTracer(names, children)
}
