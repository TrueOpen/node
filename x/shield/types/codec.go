package types

import (
	sdkcodec "github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

type msgRegistration struct {
	message   sdk.Msg
	aminoName string
}

var msgRegistrations = []msgRegistration{
	{&MsgUpdateShieldParams{}, "trueopen/x/shield/MsgUpdateShieldParams"},
	{&MsgUpdateShieldCircuitStatus{}, "trueopen/x/shield/MsgUpdateShieldCircuitStatus"},
	{&MsgDepositShield{}, "trueopen/x/shield/MsgDepositShield"},
	{&MsgCreateShieldedSession{}, "trueopen/x/shield/MsgCreateShieldedSession"},
	{&MsgDepositShieldedSession{}, "trueopen/x/shield/MsgDepositShieldedSession"},
	{&MsgMergeSplitShield{}, "trueopen/x/shield/MsgMergeSplitShield"},
	{&MsgWithdrawShield{}, "trueopen/x/shield/MsgWithdrawShield"},
}

// RegisterInterfaces registers all Shield-owned transaction messages.
func RegisterInterfaces(registrar codectypes.InterfaceRegistry) {
	for _, registration := range msgRegistrations {
		registrar.RegisterImplementations((*sdk.Msg)(nil), registration.message)
	}
	msgservice.RegisterMsgServiceDesc(registrar, &_Msg_serviceDesc)
}

// RegisterLegacyAminoCodec binds the exact amino.name declared on every Shield Msg.
func RegisterLegacyAminoCodec(cdc *sdkcodec.LegacyAmino) {
	for _, registration := range msgRegistrations {
		cdc.RegisterConcrete(registration.message, registration.aminoName, nil)
	}
	cdc.RegisterConcrete(&ShieldParamsV1{}, "trueopen/x/shield/ShieldParamsV1", nil)
}
