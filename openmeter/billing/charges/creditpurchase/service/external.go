package service

import (
	"context"
	"fmt"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/statelessx"
)

func (s *service) onExternalCreditPurchase(ctx context.Context, charge creditpurchase.Charge) (creditpurchase.Charge, error) {
	externalCreditPurchaseSettlement, err := charge.Intent.Settlement.AsExternalSettlement()
	if err != nil {
		return creditpurchase.Charge{}, err
	}

	targetStatus := externalCreditPurchaseSettlement.InitialStatus

	trigger, err := externalInitialPaymentTrigger(targetStatus)
	if err != nil {
		return creditpurchase.Charge{}, err
	}

	stateMachine, err := NewExternalCreditPurchaseStateMachine(StateMachineConfig{
		Charge:       charge,
		Adapter:      s.adapter,
		Realizations: s.realizations,
	})
	if err != nil {
		return creditpurchase.Charge{}, fmt.Errorf("new external state machine: %w", err)
	}

	advancedCharge, err := stateMachine.AdvanceUntilStateStable(ctx)
	if err != nil {
		return creditpurchase.Charge{}, fmt.Errorf("advance external state machine: %w", err)
	}
	if advancedCharge != nil {
		charge = *advancedCharge
	}

	if trigger == "" {
		return charge, nil
	}

	charge, err = stateMachine.FireAndAdvanceUntilStateStable(ctx, trigger)
	if err != nil {
		return creditpurchase.Charge{}, fmt.Errorf("fire external payment trigger %s: %w", trigger, err)
	}

	return charge, nil
}

func externalInitialPaymentTrigger(status creditpurchase.InitialPaymentSettlementStatus) (meta.Trigger, error) {
	switch status {
	case creditpurchase.CreatedInitialPaymentSettlementStatus:
		return "", nil
	case creditpurchase.AuthorizedInitialPaymentSettlementStatus:
		return billing.TriggerAuthorized, nil
	case creditpurchase.SettledInitialPaymentSettlementStatus:
		return billing.TriggerPaid, nil
	default:
		return "", fmt.Errorf("invalid initial payment settlement status: %s", status)
	}
}

type ExternalCreditPurchaseStateMachine struct {
	*stateMachine

	settleAfterAuthorization bool
}

func NewExternalCreditPurchaseStateMachine(config StateMachineConfig) (*ExternalCreditPurchaseStateMachine, error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("validate: %w", err)
	}

	if config.Realizations == nil {
		return nil, fmt.Errorf("realizations service is required")
	}

	if config.Charge.Intent.Settlement.Type() != creditpurchase.SettlementTypeExternal {
		return nil, fmt.Errorf("charge %s is not external", config.Charge.ID)
	}

	stateMachine, err := newStateMachineBase(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create external credit purchase state machine: %w", err)
	}

	out := &ExternalCreditPurchaseStateMachine{
		stateMachine: stateMachine,
	}
	out.configureStates()

	return out, nil
}

func (s *ExternalCreditPurchaseStateMachine) configureStates() {
	s.Configure(creditpurchase.StatusCreated).
		Permit(meta.TriggerNext, creditpurchase.StatusActivePaymentPending)

	s.Configure(creditpurchase.StatusActive).
		Permit(billing.TriggerAuthorized, creditpurchase.StatusActivePaymentAuthorized).
		Permit(billing.TriggerPaid, creditpurchase.StatusActivePaymentAuthorized)

	s.Configure(creditpurchase.StatusActivePaymentPending).
		OnActive(s.InitiateExternalCreditPurchaseFromCreated).
		Permit(billing.TriggerAuthorized, creditpurchase.StatusActivePaymentAuthorized).
		Permit(billing.TriggerPaid, creditpurchase.StatusActivePaymentAuthorized)

	s.Configure(creditpurchase.StatusActivePaymentAuthorized).
		OnActive(s.AuthorizeExternalPayment).
		Permit(billing.TriggerPaid, creditpurchase.StatusFinal).
		Permit(meta.TriggerNext, creditpurchase.StatusFinal, statelessx.BoolFn(s.ShouldSettleAfterAuthorization)).
		OnExitWith(billing.TriggerPaid, func(ctx context.Context, _ ...any) error {
			return s.SettleExternalPayment(ctx)
		}).
		OnExitWith(meta.TriggerNext, func(ctx context.Context, _ ...any) error {
			return s.SettleExternalPayment(ctx)
		})
}

func (s *ExternalCreditPurchaseStateMachine) ShouldSettleAfterAuthorization() bool {
	return s.settleAfterAuthorization
}

func (s *ExternalCreditPurchaseStateMachine) InitiateExternalCreditPurchaseFromCreated(ctx context.Context) error {
	currentBase := s.Charge.ChargeBase

	charge, err := s.Realizations.InitiateExternalCreditPurchase(ctx, s.Charge)
	if err != nil {
		return err
	}

	charge.ChargeBase = currentBase
	s.Charge = charge
	return nil
}

func (s *ExternalCreditPurchaseStateMachine) AuthorizeExternalPayment(ctx context.Context) error {
	currentBase := s.Charge.ChargeBase

	charge, err := s.Realizations.AuthorizeExternalPayment(ctx, s.Charge)
	if err != nil {
		return err
	}

	charge.ChargeBase = currentBase
	s.Charge = charge
	return nil
}

func (s *ExternalCreditPurchaseStateMachine) SettleExternalPayment(ctx context.Context) error {
	currentBase := s.Charge.ChargeBase

	charge, err := s.Realizations.SettleExternalPayment(ctx, s.Charge)
	if err != nil {
		return err
	}

	charge.ChargeBase = currentBase
	s.Charge = charge
	return nil
}

func (s *service) newExternalCreditPurchaseStateMachine(charge creditpurchase.Charge) (*ExternalCreditPurchaseStateMachine, error) {
	return NewExternalCreditPurchaseStateMachine(StateMachineConfig{
		Charge:       charge,
		Adapter:      s.adapter,
		Realizations: s.realizations,
	})
}

func (s *ExternalCreditPurchaseStateMachine) FireAndAdvanceUntilStateStable(ctx context.Context, trigger meta.Trigger) (creditpurchase.Charge, error) {
	// Direct paid events still authorize first; the following next transition
	// settles while leaving active.payment.authorized, before final is persisted.
	s.settleAfterAuthorization = trigger == billing.TriggerPaid &&
		(s.Charge.Status == creditpurchase.StatusActive || s.Charge.Status == creditpurchase.StatusActivePaymentPending)

	if err := s.FireAndActivate(ctx, trigger); err != nil {
		return creditpurchase.Charge{}, err
	}

	advancedCharge, err := s.AdvanceUntilStateStable(ctx)
	if err != nil {
		return creditpurchase.Charge{}, err
	}

	if advancedCharge != nil {
		return *advancedCharge, nil
	}

	return s.GetCharge(), nil
}

func (s *service) HandleExternalPaymentAuthorized(ctx context.Context, charge creditpurchase.Charge) (creditpurchase.Charge, error) {
	return transaction.Run(ctx, s.adapter, func(ctx context.Context) (creditpurchase.Charge, error) {
		stateMachine, err := s.newExternalCreditPurchaseStateMachine(charge)
		if err != nil {
			return creditpurchase.Charge{}, err
		}

		charge, err := stateMachine.FireAndAdvanceUntilStateStable(ctx, billing.TriggerAuthorized)
		if err != nil {
			return creditpurchase.Charge{}, err
		}

		return charge, nil
	})
}

func (s *service) HandleExternalPaymentSettled(ctx context.Context, charge creditpurchase.Charge) (creditpurchase.Charge, error) {
	return transaction.Run(ctx, s.adapter, func(ctx context.Context) (creditpurchase.Charge, error) {
		stateMachine, err := s.newExternalCreditPurchaseStateMachine(charge)
		if err != nil {
			return creditpurchase.Charge{}, err
		}

		charge, err := stateMachine.FireAndAdvanceUntilStateStable(ctx, billing.TriggerPaid)
		if err != nil {
			return creditpurchase.Charge{}, err
		}

		return charge, nil
	})
}
