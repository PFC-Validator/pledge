package routes

import (
	sdk "github.com/cosmos/cosmos-sdk/types"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	porttypes "github.com/cosmos/ibc-go/v11/modules/core/05-port/types"

	"github.com/terra-money/core/v2/x/routes/keeper"
)

// IBCMiddleware sits on top of the transfer stack and tells the keeper how
// the packets of its requests ended. It changes nothing for other packets.
type IBCMiddleware struct {
	porttypes.IBCModule
	porttypes.ICS4Wrapper
	keeper *keeper.Keeper
}

var _ porttypes.Middleware = (*IBCMiddleware)(nil)

// NewIBCMiddleware returns the layer for IBCStackBuilder.Next. It must be the
// last, so that it sees the balance after every other layer has run.
func NewIBCMiddleware(k *keeper.Keeper) *IBCMiddleware { return &IBCMiddleware{keeper: k} }

// SetUnderlyingApplication sets the rest of the transfer stack.
func (m *IBCMiddleware) SetUnderlyingApplication(app porttypes.IBCModule) { m.IBCModule = app }

// SetICS4Wrapper sets what is above, normally the channel keeper.
func (m *IBCMiddleware) SetICS4Wrapper(w porttypes.ICS4Wrapper) { m.ICS4Wrapper = w }

// UnmarshalPacketData leaves the encoding to the transfer application.
func (m *IBCMiddleware) UnmarshalPacketData(ctx sdk.Context, port, channel string, b []byte) (any, string, error) {
	return m.IBCModule.(porttypes.PacketDataUnmarshaler).UnmarshalPacketData(ctx, port, channel, b)
}

// OnAcknowledgementPacket records a delivery or a refund.
func (m *IBCMiddleware) OnAcknowledgementPacket(ctx sdk.Context, version string, packet channeltypes.Packet, ack []byte, relayer sdk.AccAddress) error {
	return m.keeper.OnAcknowledgement(ctx, packet, ack, func(ctx sdk.Context) error {
		return m.IBCModule.OnAcknowledgementPacket(ctx, version, packet, ack, relayer)
	})
}

// OnTimeoutPacket records a refund.
func (m *IBCMiddleware) OnTimeoutPacket(ctx sdk.Context, version string, packet channeltypes.Packet, relayer sdk.AccAddress) error {
	return m.keeper.OnTimeout(ctx, packet, func(ctx sdk.Context) error {
		return m.IBCModule.OnTimeoutPacket(ctx, version, packet, relayer)
	})
}
