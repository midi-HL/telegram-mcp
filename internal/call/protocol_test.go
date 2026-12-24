package call

import (
	"context"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

type fakeInvoker struct{}

func (fakeInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return nil
}

func TestProtocolReflectorDisabledOnCallRequest(t *testing.T) {
	req := &tg.PhoneRequestCallRequest{Protocol: tg.PhoneCallProtocol{UDPReflector: true}}
	if err := (dialInvoker{fakeInvoker{}, nil, nil}).Invoke(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if req.Protocol.UDPReflector {
		t.Fatal("PhoneRequestCallRequest.Protocol.UDPReflector 应为 false")
	}
}

func TestProtocolReflectorDisabledOnAcceptCall(t *testing.T) {
	req := &tg.PhoneAcceptCallRequest{Protocol: tg.PhoneCallProtocol{UDPReflector: true}}
	if err := (dialInvoker{fakeInvoker{}, nil, nil}).Invoke(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if req.Protocol.UDPReflector {
		t.Fatal("PhoneAcceptCallRequest.Protocol.UDPReflector 应为 false")
	}
}
