package liquidstaking

import (
	"fmt"
	"strconv"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/client/tx"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/spf13/cobra"
)

func NewTxCmd() *cobra.Command {
	root := &cobra.Command{Use: ModuleName, Short: "Native liquid staking transactions", RunE: client.ValidateCmd}
	stake := &cobra.Command{
		Use:   "stake [deposit] [minimum-receipt-base-units] [deadline-height]",
		Short: "Delegate native stake and receive transferable xLUNA",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, err := client.GetClientTxContext(cmd)
			if err != nil {
				return err
			}
			coin, err := sdk.ParseCoinNormalized(args[0])
			if err != nil {
				return err
			}
			if !coin.IsPositive() {
				return fmt.Errorf("deposit must be positive")
			}
			min, ok := math.NewIntFromString(args[1])
			if !ok || min.IsNegative() {
				return fmt.Errorf("minimum receipt units must be a non-negative integer")
			}
			height, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil || height <= 0 {
				return fmt.Errorf("deadline must be a positive block height")
			}
			msg := &MsgStake{Depositor: ctx.GetFromAddress().String(), Deposit: coin, MinShares: min.String(), DeadlineHeight: height}
			return tx.GenerateOrBroadcastTxCLI(ctx, cmd.Flags(), msg)
		},
	}
	flags.AddTxFlagsToCmd(stake)
	root.AddCommand(stake)
	return root
}

func NewQueryCmd() *cobra.Command {
	root := &cobra.Command{Use: ModuleName, Short: "Native liquid staking queries", RunE: client.ValidateCmd}
	params := &cobra.Command{Use: "params", Short: "Show issuance status, validators and weights", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, err := client.GetClientQueryContext(cmd)
		if err != nil {
			return err
		}
		response, err := NewQueryClient(ctx).Params(cmd.Context(), &QueryParamsRequest{})
		if err != nil {
			return err
		}
		return ctx.PrintProto(response)
	}}
	flags.AddQueryFlagsToCmd(params)
	root.AddCommand(params)
	return root
}
