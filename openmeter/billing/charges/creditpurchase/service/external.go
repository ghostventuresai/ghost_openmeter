package service

import (
	"context"
	"fmt"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	chargestatemachine "github.com/openmeterio/openmeter/openmeter/billing/charges/statemachine"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/statelessx"
)

func (s *service) onExternalCreditPurchase(ctx context.Context, charge creditpurchase.Charge) (creditpurchase.Charge, error) {
	externalCreditPurchaseSettlement, err := charge.Intent.Settlement.AsExternalSettlement()
	if err != nil {
		return creditpurchase.Charge{}, err
	}

	targetStatus := externalCreditPurchaseSettlement.InitialStatus

	trigger, hasTrigger, err := externalInitialPaymentTrigger(targetStatus)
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

	if !hasTrigger {
		return charge, nil
	}

	if err := stateMachine.FireAndActivate(ctx, trigger); err != nil {
		return creditpurchase.Charge{}, fmt.Errorf("fire external payment trigger %s: %w", trigger, err)
	}

	return stateMachine.GetCharge(), nil
}

func externalInitialPaymentTrigger(status creditpurchase.InitialPaymentSettlementStatus) (meta.Trigger, bool, error) {
	switch status {
	case creditpurchase.CreatedInitialPaymentSettlementStatus:
		return "", false, nil
	case creditpurchase.AuthorizedInitialPaymentSettlementStatus:
		return billing.TriggerAuthorized, true, nil
	case creditpurchase.SettledInitialPaymentSettlementStatus,
		creditpurchase.AuthorizedAndSettledInitialPaymentSettlementStatus:
		return billing.TriggerPaid, true, nil
	default:
		return "", false, fmt.Errorf("invalid initial payment settlement status: %s", status)
	}
}

type ExternalCreditPurchaseStateMachine struct {
	*stateMachine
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
		Permit(billing.TriggerPaid, creditpurchase.StatusFinal)

	s.Configure(creditpurchase.StatusActivePaymentPending).
		OnEntryFrom(meta.TriggerNext, statelessx.EntryFunc(s.InitiateExternalCreditPurchaseFromCreated)).
		Permit(billing.TriggerAuthorized, creditpurchase.StatusActivePaymentAuthorized).
		Permit(billing.TriggerPaid, creditpurchase.StatusFinal)

	s.Configure(creditpurchase.StatusActivePaymentAuthorized).
		OnEntryFrom(billing.TriggerAuthorized, statelessx.EntryFunc(s.AuthorizeExternalPayment)).
		Permit(billing.TriggerPaid, creditpurchase.StatusFinal)

	s.Configure(creditpurchase.StatusFinal).
		OnEntryFrom(billing.TriggerPaid, statelessx.EntryFunc(s.HandleExternalPaymentPaid))
}

func (s *ExternalCreditPurchaseStateMachine) InitiateExternalCreditPurchaseFromCreated(ctx context.Context) error {
	currentBase := s.Charge.ChargeBase
	eventCharge := s.Charge
	eventCharge.Status = creditpurchase.StatusCreated

	charge, err := s.Realizations.InitiateExternalCreditPurchase(ctx, eventCharge)
	if err != nil {
		return err
	}

	charge.ChargeBase = currentBase
	s.Charge = charge
	return nil
}

func (s *ExternalCreditPurchaseStateMachine) AuthorizeExternalPayment(ctx context.Context) error {
	switch s.Charge.Status {
	case creditpurchase.StatusActive, creditpurchase.StatusActivePaymentPending, creditpurchase.StatusActivePaymentAuthorized:
	default:
		return fmt.Errorf("%w: authorize external payment [status=%s,id=%s]", chargestatemachine.ErrUnsupportedOperation, s.Charge.Status, s.Charge.ID)
	}

	currentBase := s.Charge.ChargeBase
	eventCharge := s.Charge
	eventCharge.Status = creditpurchase.StatusActivePaymentPending

	charge, err := s.Realizations.AuthorizeExternalPayment(ctx, eventCharge)
	if err != nil {
		return err
	}

	charge.ChargeBase = currentBase
	s.Charge = charge
	return nil
}

func (s *ExternalCreditPurchaseStateMachine) SettleExternalPayment(ctx context.Context) error {
	currentBase := s.Charge.ChargeBase
	eventCharge := s.Charge
	eventCharge.Status = creditpurchase.StatusActivePaymentAuthorized

	charge, err := s.Realizations.SettleExternalPayment(ctx, eventCharge)
	if err != nil {
		return err
	}

	charge.ChargeBase = currentBase
	s.Charge = charge
	return nil
}

func (s *ExternalCreditPurchaseStateMachine) AuthorizeAndSettleExternalPayment(ctx context.Context) error {
	currentBase := s.Charge.ChargeBase
	eventCharge := s.Charge
	eventCharge.Status = creditpurchase.StatusActivePaymentPending

	charge, err := s.Realizations.AuthorizeExternalPayment(ctx, eventCharge)
	if err != nil {
		return err
	}

	eventCharge = charge
	eventCharge.Status = creditpurchase.StatusActivePaymentAuthorized

	charge, err = s.Realizations.SettleExternalPayment(ctx, eventCharge)
	if err != nil {
		return err
	}

	charge.ChargeBase = currentBase
	s.Charge = charge
	return nil
}

func (s *ExternalCreditPurchaseStateMachine) HandleExternalPaymentPaid(ctx context.Context) error {
	if s.Charge.Realizations.ExternalPaymentSettlement != nil {
		return s.SettleExternalPayment(ctx)
	}

	return s.AuthorizeAndSettleExternalPayment(ctx)
}

func (s *service) newExternalCreditPurchaseStateMachine(charge creditpurchase.Charge) (*ExternalCreditPurchaseStateMachine, error) {
	return NewExternalCreditPurchaseStateMachine(StateMachineConfig{
		Charge:       charge,
		Adapter:      s.adapter,
		Realizations: s.realizations,
	})
}

func (s *service) HandleExternalPaymentAuthorized(ctx context.Context, charge creditpurchase.Charge) (creditpurchase.Charge, error) {
	return transaction.Run(ctx, s.adapter, func(ctx context.Context) (creditpurchase.Charge, error) {
		stateMachine, err := s.newExternalCreditPurchaseStateMachine(charge)
		if err != nil {
			return creditpurchase.Charge{}, err
		}

		if err := stateMachine.FireAndActivate(ctx, billing.TriggerAuthorized); err != nil {
			return creditpurchase.Charge{}, err
		}

		return stateMachine.GetCharge(), nil
	})
}

func (s *service) HandleExternalPaymentSettled(ctx context.Context, charge creditpurchase.Charge) (creditpurchase.Charge, error) {
	return transaction.Run(ctx, s.adapter, func(ctx context.Context) (creditpurchase.Charge, error) {
		stateMachine, err := s.newExternalCreditPurchaseStateMachine(charge)
		if err != nil {
			return creditpurchase.Charge{}, err
		}

		if err := stateMachine.FireAndActivate(ctx, billing.TriggerPaid); err != nil {
			return creditpurchase.Charge{}, err
		}

		return stateMachine.GetCharge(), nil
	})
}
