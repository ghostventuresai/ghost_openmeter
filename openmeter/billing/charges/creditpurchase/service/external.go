package service

import (
	"context"
	"fmt"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	chargestatemachine "github.com/openmeterio/openmeter/openmeter/billing/charges/statemachine"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/statelessx"
)

var (
	triggerExternalPaymentSettled              meta.Trigger = "external_payment_settled"
	triggerExternalPaymentAuthorizedAndSettled meta.Trigger = "external_payment_authorized_and_settled"
)

func (s *service) onExternalCreditPurchase(ctx context.Context, charge creditpurchase.Charge) (creditpurchase.Charge, error) {
	externalCreditPurchaseSettlement, err := charge.Intent.Settlement.AsExternalSettlement()
	if err != nil {
		return creditpurchase.Charge{}, err
	}

	targetStatus := externalCreditPurchaseSettlement.InitialStatus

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

	switch targetStatus {
	case creditpurchase.CreatedInitialPaymentSettlementStatus:
		return charge, nil
	case creditpurchase.AuthorizedInitialPaymentSettlementStatus:
		if err := stateMachine.AuthorizeExternalPayment(ctx); err != nil {
			return creditpurchase.Charge{}, fmt.Errorf("authorize external payment: %w", err)
		}
	case creditpurchase.SettledInitialPaymentSettlementStatus,
		creditpurchase.AuthorizedAndSettledInitialPaymentSettlementStatus:
		if err := stateMachine.FireAndActivate(ctx, triggerExternalPaymentAuthorizedAndSettled); err != nil {
			return creditpurchase.Charge{}, fmt.Errorf("authorize and settle external payment: %w", err)
		}
	default:
		return creditpurchase.Charge{}, fmt.Errorf("invalid initial payment settlement status: %s", targetStatus)
	}

	return stateMachine.GetCharge(), nil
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
		Permit(meta.TriggerNext, creditpurchase.StatusActive)

	s.Configure(creditpurchase.StatusActive).
		OnEntryFrom(meta.TriggerNext, statelessx.EntryFunc(s.InitiateExternalCreditPurchaseFromCreated)).
		Permit(triggerExternalPaymentSettled, creditpurchase.StatusFinal).
		Permit(triggerExternalPaymentAuthorizedAndSettled, creditpurchase.StatusFinal)

	s.Configure(creditpurchase.StatusFinal).
		OnEntryFrom(triggerExternalPaymentSettled, statelessx.EntryFunc(s.SettleExternalPayment)).
		OnEntryFrom(triggerExternalPaymentAuthorizedAndSettled, statelessx.EntryFunc(s.AuthorizeAndSettleExternalPayment))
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
	if s.Charge.Realizations.ExternalPaymentSettlement != nil {
		charge, err := s.Realizations.AuthorizeExternalPayment(ctx, s.Charge)
		if err != nil {
			return err
		}

		s.Charge = charge
		return nil
	}

	if s.Charge.Status != creditpurchase.StatusActive {
		return fmt.Errorf("%w: authorize external payment [status=%s,id=%s]", chargestatemachine.ErrUnsupportedOperation, s.Charge.Status, s.Charge.ID)
	}

	charge, err := s.Realizations.AuthorizeExternalPayment(ctx, s.Charge)
	if err != nil {
		return err
	}

	s.Charge = charge
	return nil
}

func (s *ExternalCreditPurchaseStateMachine) SettleExternalPayment(ctx context.Context) error {
	currentBase := s.Charge.ChargeBase
	eventCharge := s.Charge
	eventCharge.Status = creditpurchase.StatusActive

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
	eventCharge.Status = creditpurchase.StatusActive

	charge, err := s.Realizations.AuthorizeAndSettleExternalPayment(ctx, eventCharge)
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

func (s *service) HandleExternalPaymentAuthorized(ctx context.Context, charge creditpurchase.Charge) (creditpurchase.Charge, error) {
	return transaction.Run(ctx, s.adapter, func(ctx context.Context) (creditpurchase.Charge, error) {
		stateMachine, err := s.newExternalCreditPurchaseStateMachine(charge)
		if err != nil {
			return creditpurchase.Charge{}, err
		}

		if err := stateMachine.AuthorizeExternalPayment(ctx); err != nil {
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

		trigger := triggerExternalPaymentSettled
		if charge.Realizations.ExternalPaymentSettlement == nil {
			trigger = triggerExternalPaymentAuthorizedAndSettled
		}

		if err := stateMachine.FireAndActivate(ctx, trigger); err != nil {
			return creditpurchase.Charge{}, err
		}

		return stateMachine.GetCharge(), nil
	})
}
