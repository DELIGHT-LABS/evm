package keeper

import (
	"encoding/json"
	"sync"

	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/native"
	ethparams "github.com/ethereum/go-ethereum/params"

	"github.com/cosmos/evm/x/vm/tracer/prestate"
	"github.com/cosmos/evm/x/vm/types"
)

type queryTracerFactory struct {
	context         *tracers.Context
	chainConfig     *ethparams.ChainConfig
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
	if !tracers.DefaultDirectory.IsJS(name) {
		synchronizeNativeTracer(tracer)
	}
	switch name {
	case "callTracerLegacy":
		finalizeLegacyCallTrace(tracer)
	case "prestateTracer":
		if len(config) > 0 {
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

// Geth native tracers share an interruption error between Stop and GetResult.
// Lock only the leaf so a mux can still interrupt a running JS result callback.
func synchronizeNativeTracer(tracer *tracers.Tracer) {
	stop, getResult := tracer.Stop, tracer.GetResult
	if stop == nil {
		return
	}
	var mu sync.Mutex
	tracer.Stop = func(err error) {
		mu.Lock()
		defer mu.Unlock()
		stop(err)
	}
	tracer.GetResult = func() (json.RawMessage, error) {
		mu.Lock()
		defer mu.Unlock()
		return getResult()
	}
}

// ValidateNativeTracerConfig checks historical requests before replay. Walk mux
// children explicitly: constructing a mux through geth would also execute JS.
func ValidateNativeTracerConfig(name string, config json.RawMessage) error {
	if name == "" || tracers.DefaultDirectory.IsJS(name) {
		return nil
	}
	if name == "muxTracer" {
		children, err := muxConfigs(config)
		if err != nil {
			return err
		}
		for child, cfg := range children {
			if err := ValidateNativeTracerConfig(child, cfg); err != nil {
				return err
			}
		}
		return nil
	}
	_, err := tracers.DefaultDirectory.New(name, &tracers.Context{}, config, types.GetEthChainConfig())
	return err
}

func muxConfigs(config json.RawMessage) (map[string]json.RawMessage, error) {
	if len(config) == 0 {
		return nil, nil
	}
	var configs map[string]json.RawMessage
	if err := json.Unmarshal(config, &configs); err != nil {
		return nil, err
	}
	return configs, nil
}

func (f *queryTracerFactory) newMux(config json.RawMessage) (*tracers.Tracer, error) {
	configs, err := muxConfigs(config)
	if err != nil {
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
		if child.Stop == nil {
			child.Stop = func(error) {}
		}
		children = append(children, child)
	}
	return native.NewMuxTracer(names, children)
}
