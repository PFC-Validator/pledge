package keeper

import (
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

type commandHandler struct{ k *Keeper }

// CommandHandler lets x/topics run jobs. It is registered there under
// expected.HandlerJobRun.
func (k *Keeper) CommandHandler() expected.CommandHandler { return commandHandler{k} }

func decodeCommand(body []byte) (types.RunCommand, error) {
	var c types.RunCommand
	err := pledgeway.DecodeCanonical(body, &c)
	if err == nil {
		_, _, err = pledgeway.ParseRef(c.Job, types.Ceilings().MaxIdLength)
	}
	return c, pledgeway.Terminal(err)
}

// Validate checks the body. The job may still be created after the command is
// queued, so its absence is no error here.
func (h commandHandler) Validate(_ sdk.Context, _ uint32, body []byte) error {
	_, err := decodeCommand(body)
	return err
}

// Handle does the job's work, and the executor earns the reward. The command
// is done once its epoch is resolved, whoever did it.
func (h commandHandler) Handle(ctx sdk.Context, req expected.CommandRequest) (effects []pledgeway.EffectRef, err error) {
	c, err := decodeCommand(req.Body)
	if err != nil {
		return nil, err
	}
	done, _, err := h.k.Run(ctx, &types.MsgRunJob{Keeper: req.Executor, Job: c.Job, Epoch: c.Epoch})
	if err != nil {
		// What is final for a reservation is not for a job, because the job
		// can be funded again.
		codespace, code, log := errorsmod.ABCIInfo(err, true)
		return nil, errorsmod.ABCIError(codespace, code, log)
	}
	last := done[len(done)-1]
	if last.Epoch != c.Epoch || last.State == types.ExecutionState_EXECUTION_STATE_RUNNING {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "epoch %d of job %s is not resolved yet: run the job itself first", c.Epoch, c.Job)
	}
	effects = append(effects, last.Effects...)
	if last.Reward != nil {
		effects = append(effects, *last.Reward)
	}
	return effects, nil
}
