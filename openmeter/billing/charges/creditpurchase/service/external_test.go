package service

import (
	"context"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	creditpurchaserealizations "github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase/service/realizations"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/lineage"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/ledgertransaction"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/payment"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestExternalCreditPurchaseStateMachineAdvancesCreatedChargeToPaymentPending(t *testing.T) {
	// given:
	// - a created external credit-purchase charge
	// when:
	// - the external state machine advances until stable
	// then:
	// - it grants credits, backfills lineage, and persists the payment-pending status
	fixture := newExternalStateMachineTestMachine(
		t,
		creditpurchase.StatusCreated,
		alpacadecimal.NewFromFloat(0.5),
	)

	advancedCharge, err := fixture.stateMachine.AdvanceUntilStateStable(t.Context())

	require.NoError(t, err)
	require.NotNil(t, advancedCharge)
	require.Equal(t, creditpurchase.StatusActivePaymentPending, advancedCharge.Status)
	require.Equal(t, creditpurchase.StatusActivePaymentPending, fixture.adapter.updatedBase.Status)
	require.NotNil(t, advancedCharge.Realizations.CreditGrantRealization)
	require.Equal(t, "initiated-ledger-tx", advancedCharge.Realizations.CreditGrantRealization.TransactionGroupID)
	require.Nil(t, advancedCharge.Realizations.ExternalPaymentSettlement)
	require.Equal(t, 1, fixture.adapter.createCreditGrantCalls)
	require.Equal(t, fixture.charge.GetChargeID(), fixture.adapter.createdGrantChargeID)
	require.Equal(t, "initiated-ledger-tx", fixture.adapter.createdGrantInput.TransactionGroupID)
	require.False(t, fixture.adapter.createdGrantInput.GrantedAt.IsZero())
	fixture.lineageService.AssertExpectations(t)
}

func TestExternalCreditPurchaseStateMachineUsesRoundedCreditAmount(t *testing.T) {
	// given:
	// - a created external credit-purchase charge with a sub-cent credit amount
	// when:
	// - the external state machine grants credits and authorizes payment
	// then:
	// - lineage and payment realization both use the currency-rounded credit amount
	expectedAmount := alpacadecimal.NewFromFloat(100.12)
	charge := newExternalStateMachineTestChargeWithInput(externalStateMachineTestChargeInput{
		status:        creditpurchase.StatusCreated,
		costBasis:     alpacadecimal.NewFromFloat(0.5),
		creditAmount:  alpacadecimal.NewFromFloat(100.123),
		initialStatus: creditpurchase.CreatedInitialPaymentSettlementStatus,
	})

	calc, err := charge.Intent.Currency.Calculator()
	require.NoError(t, err)
	require.True(t, calc.IsRoundedToPrecision(charge.Intent.CreditAmount))
	require.Equal(t, 100.12, charge.Intent.CreditAmount.InexactFloat64())

	adapter := &externalStateMachineAdapter{}
	lineageService := &externalStateMachineLineage{}
	handler := &externalStateMachineHandler{
		onCreditPurchaseInitiated: func(ctx context.Context, charge creditpurchase.Charge) (ledgertransaction.GroupReference, error) {
			require.Equal(t, expectedAmount.InexactFloat64(), charge.Intent.CreditAmount.InexactFloat64())
			return ledgertransaction.GroupReference{TransactionGroupID: "initiated-ledger-tx"}, nil
		},
		onCreditPurchasePaymentAuthorized: func(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error) {
			require.Equal(t, expectedAmount.InexactFloat64(), input.Charge.Intent.CreditAmount.InexactFloat64())
			return ledgertransaction.GroupReference{TransactionGroupID: "authorized-ledger-tx"}, nil
		},
	}
	realizationsService := newExternalStateMachineRealizations(t, adapter, handler, lineageService)

	lineageService.On("BackfillAdvanceLineageSegments",
		mock.Anything,
		mock.MatchedBy(func(input lineage.BackfillAdvanceLineageSegmentsInput) bool {
			return input.Amount.Equal(expectedAmount)
		})).
		Return(nil).
		Once()

	stateMachine, err := NewExternalCreditPurchaseStateMachine(StateMachineConfig{
		Charge:       charge,
		Adapter:      adapter,
		Realizations: realizationsService,
	})
	require.NoError(t, err)

	_, err = stateMachine.AdvanceUntilStateStable(t.Context())
	require.NoError(t, err)

	err = stateMachine.FireAndActivate(t.Context(), billing.TriggerAuthorized)
	require.NoError(t, err)
	require.Equal(t, expectedAmount.InexactFloat64(), adapter.createdExternalPayment.Amount.InexactFloat64())
	lineageService.AssertExpectations(t)
}

func TestExternalCreditPurchaseServiceRoutesInitialStatuses(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		initialStatus           creditpurchase.InitialPaymentSettlementStatus
		wantStatus              creditpurchase.Status
		wantPaymentStatus       *payment.Status
		wantAuthorizedCalls     int
		wantSettledCalls        int
		wantCreatePaymentCalls  int
		wantUpdatePaymentCalls  int
		wantUpdateChargeCalls   int
		wantUpdatedChargeStatus creditpurchase.Status
	}{
		{
			name:                    "created",
			initialStatus:           creditpurchase.CreatedInitialPaymentSettlementStatus,
			wantStatus:              creditpurchase.StatusActivePaymentPending,
			wantUpdateChargeCalls:   1,
			wantUpdatedChargeStatus: creditpurchase.StatusActivePaymentPending,
		},
		{
			name:                    "authorized",
			initialStatus:           creditpurchase.AuthorizedInitialPaymentSettlementStatus,
			wantStatus:              creditpurchase.StatusActivePaymentAuthorized,
			wantPaymentStatus:       lo.ToPtr(payment.StatusAuthorized),
			wantAuthorizedCalls:     1,
			wantCreatePaymentCalls:  1,
			wantUpdateChargeCalls:   2,
			wantUpdatedChargeStatus: creditpurchase.StatusActivePaymentAuthorized,
		},
		{
			name:                    "settled",
			initialStatus:           creditpurchase.SettledInitialPaymentSettlementStatus,
			wantStatus:              creditpurchase.StatusFinal,
			wantPaymentStatus:       lo.ToPtr(payment.StatusSettled),
			wantAuthorizedCalls:     1,
			wantSettledCalls:        1,
			wantCreatePaymentCalls:  1,
			wantUpdatePaymentCalls:  1,
			wantUpdateChargeCalls:   2,
			wantUpdatedChargeStatus: creditpurchase.StatusFinal,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given:
			// - a created external credit-purchase charge with a provider initial status
			// when:
			// - the credit-purchase service starts the external lifecycle
			// then:
			// - it routes the initial status through the expected state-machine transitions
			charge := newExternalStateMachineTestChargeWithInput(externalStateMachineTestChargeInput{
				status:        creditpurchase.StatusCreated,
				costBasis:     alpacadecimal.NewFromFloat(0.5),
				creditAmount:  alpacadecimal.NewFromFloat(100),
				initialStatus: tc.initialStatus,
			})

			adapter := &externalStateMachineAdapter{}
			lineageService := &externalStateMachineLineage{}

			var initiatedCalls int
			var authorizedCalls int
			var settledCalls int
			handler := &externalStateMachineHandler{
				onCreditPurchaseInitiated: func(ctx context.Context, charge creditpurchase.Charge) (ledgertransaction.GroupReference, error) {
					initiatedCalls++
					require.Equal(t, creditpurchase.StatusActivePaymentPending, charge.Status)
					require.Nil(t, charge.Realizations.CreditGrantRealization)
					require.Nil(t, charge.Realizations.ExternalPaymentSettlement)
					return ledgertransaction.GroupReference{TransactionGroupID: "initiated-ledger-tx"}, nil
				},
				onCreditPurchasePaymentAuthorized: func(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error) {
					authorizedCalls++
					require.Equal(t, tc.wantStatus, input.Charge.Status)
					require.NotNil(t, input.Charge.Realizations.CreditGrantRealization)
					require.Nil(t, input.Charge.Realizations.ExternalPaymentSettlement)
					return ledgertransaction.GroupReference{TransactionGroupID: "authorized-ledger-tx"}, nil
				},
				onCreditPurchasePaymentSettled: func(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error) {
					settledCalls++
					require.Equal(t, tc.wantStatus, input.Charge.Status)
					require.NotNil(t, input.Charge.Realizations.CreditGrantRealization)
					require.NotNil(t, input.Charge.Realizations.ExternalPaymentSettlement)
					require.Equal(t, payment.StatusAuthorized, input.Charge.Realizations.ExternalPaymentSettlement.Status)
					return ledgertransaction.GroupReference{TransactionGroupID: "settled-ledger-tx"}, nil
				},
			}
			realizationsService := newExternalStateMachineRealizations(t, adapter, handler, lineageService)
			svc := &service{
				adapter:      adapter,
				realizations: realizationsService,
			}

			lineageService.On("BackfillAdvanceLineageSegments",
				mock.Anything,
				mock.MatchedBy(func(input lineage.BackfillAdvanceLineageSegmentsInput) bool {
					return input.Namespace == charge.Namespace &&
						input.CustomerID == charge.Intent.CustomerID &&
						input.Currency == charge.Intent.Currency &&
						input.Amount.Equal(charge.Intent.CreditAmount) &&
						input.BackingTransactionGroupID == "initiated-ledger-tx"
				})).
				Return(nil).
				Once()

			got, err := svc.onExternalCreditPurchase(t.Context(), charge)

			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, got.Status)
			require.NotNil(t, got.Realizations.CreditGrantRealization)
			require.Equal(t, "initiated-ledger-tx", got.Realizations.CreditGrantRealization.TransactionGroupID)
			if tc.wantPaymentStatus == nil {
				require.Nil(t, got.Realizations.ExternalPaymentSettlement)
			} else {
				require.NotNil(t, got.Realizations.ExternalPaymentSettlement)
				require.Equal(t, *tc.wantPaymentStatus, got.Realizations.ExternalPaymentSettlement.Status)
			}
			require.Equal(t, 1, initiatedCalls)
			require.Equal(t, tc.wantAuthorizedCalls, authorizedCalls)
			require.Equal(t, tc.wantSettledCalls, settledCalls)
			require.Equal(t, tc.wantCreatePaymentCalls, adapter.createExternalPaymentCalls)
			require.Equal(t, tc.wantUpdatePaymentCalls, adapter.updateExternalPaymentCalls)
			require.Equal(t, tc.wantUpdateChargeCalls, adapter.updateChargeCalls)
			require.Equal(t, tc.wantUpdatedChargeStatus, adapter.updatedBase.Status)
			lineageService.AssertExpectations(t)
		})
	}
}

func TestExternalCreditPurchaseStateMachineRejectsNonPositiveCostBasis(t *testing.T) {
	for _, tc := range []struct {
		name      string
		costBasis alpacadecimal.Decimal
	}{
		{
			name:      "zero",
			costBasis: alpacadecimal.Zero,
		},
		{
			name:      "negative",
			costBasis: alpacadecimal.NewFromFloat(-0.5),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given:
			// - a created external credit-purchase charge with non-positive cost basis
			// when:
			// - the external state machine tries to leave created
			// then:
			// - it fails with a validation error before creating realizations or persisting status
			charge := newExternalStateMachineTestCharge(creditpurchase.StatusCreated, tc.costBasis)
			adapter := &externalStateMachineAdapter{}
			handler := &externalStateMachineHandler{}
			lineageService := &externalStateMachineLineage{}
			realizationsService := newExternalStateMachineRealizations(t, adapter, handler, lineageService)

			stateMachine, err := NewExternalCreditPurchaseStateMachine(StateMachineConfig{
				Charge:       charge,
				Adapter:      adapter,
				Realizations: realizationsService,
			})
			require.NoError(t, err)

			advancedCharge, err := stateMachine.AdvanceUntilStateStable(t.Context())

			require.Error(t, err)
			require.ErrorContains(t, err, "cost basis must be positive")
			require.True(t, models.IsGenericValidationError(err))
			require.Nil(t, advancedCharge)
			require.Zero(t, adapter.createCreditGrantCalls)
			require.Zero(t, adapter.createExternalPaymentCalls)
			require.Zero(t, adapter.updateChargeCalls)
			lineageService.AssertNotCalled(t, "BackfillAdvanceLineageSegments", mock.Anything, mock.Anything)
		})
	}
}

func TestExternalCreditPurchaseStateMachineAuthorizesAndSettlesPayment(t *testing.T) {
	// given:
	// - an active external credit-purchase charge with granted credits
	// when:
	// - the payment is authorized and then settled
	// then:
	// - payment realization moves to settled and the charge becomes final
	charge, handler := newAuthorizeSettleFixture(
		t,
		creditpurchase.StatusActivePaymentAuthorized,
		creditpurchase.StatusFinal,
	)
	adapter := &externalStateMachineAdapter{}
	lineageService := &externalStateMachineLineage{}
	realizationsService := newExternalStateMachineRealizations(t, adapter, handler, lineageService)

	stateMachine, err := NewExternalCreditPurchaseStateMachine(StateMachineConfig{
		Charge:       charge,
		Adapter:      adapter,
		Realizations: realizationsService,
	})
	require.NoError(t, err)

	err = stateMachine.FireAndActivate(t.Context(), billing.TriggerAuthorized)
	require.NoError(t, err)
	require.Equal(t, creditpurchase.StatusActivePaymentAuthorized, stateMachine.GetCharge().Status)
	require.NotNil(t, stateMachine.GetCharge().Realizations.ExternalPaymentSettlement)
	require.Equal(t, payment.StatusAuthorized, stateMachine.GetCharge().Realizations.ExternalPaymentSettlement.Status)
	require.Equal(t, "authorized-ledger-tx", stateMachine.GetCharge().Realizations.ExternalPaymentSettlement.Authorized.TransactionGroupID)
	require.Equal(t, 1, adapter.createExternalPaymentCalls)
	require.Equal(t, 1, adapter.updateChargeCalls)
	require.Equal(t, creditpurchase.StatusActivePaymentAuthorized, adapter.updatedBase.Status)

	err = stateMachine.FireAndActivate(t.Context(), billing.TriggerPaid)
	require.NoError(t, err)

	settledCharge := stateMachine.GetCharge()
	require.Equal(t, creditpurchase.StatusFinal, settledCharge.Status)
	require.NotNil(t, settledCharge.Realizations.ExternalPaymentSettlement)
	require.Equal(t, payment.StatusSettled, settledCharge.Realizations.ExternalPaymentSettlement.Status)
	require.Equal(t, "authorized-ledger-tx", settledCharge.Realizations.ExternalPaymentSettlement.Authorized.TransactionGroupID)
	require.Equal(t, "settled-ledger-tx", settledCharge.Realizations.ExternalPaymentSettlement.Settled.TransactionGroupID)
	require.Equal(t, 1, adapter.updateExternalPaymentCalls)
	require.Equal(t, 2, adapter.updateChargeCalls)
}

func TestExternalCreditPurchaseStateMachineAuthorizationUsesRealizationDuplicateGuard(t *testing.T) {
	// given:
	// - a payment-pending external credit-purchase charge that already has an authorized payment realization
	// when:
	// - the state machine receives another authorized trigger
	// then:
	// - the realization service reports the duplicate payment and the charge status is not persisted
	charge := newExternalStateMachineTestCharge(creditpurchase.StatusActivePaymentPending, alpacadecimal.NewFromFloat(0.5))
	charge.Realizations.CreditGrantRealization = &ledgertransaction.TimedGroupReference{
		GroupReference: ledgertransaction.GroupReference{TransactionGroupID: "initiated-ledger-tx"},
		Time:           time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	charge.Realizations.ExternalPaymentSettlement = &payment.External{
		Payment: payment.Payment{
			NamespacedID: models.NamespacedID{
				Namespace: charge.Namespace,
				ID:        "external-payment-1",
			},
			Base: payment.Base{
				ServicePeriod: charge.Intent.ServicePeriod,
				Amount:        charge.Intent.CreditAmount,
				Status:        payment.StatusAuthorized,
				Authorized: &ledgertransaction.TimedGroupReference{
					GroupReference: ledgertransaction.GroupReference{TransactionGroupID: "authorized-ledger-tx"},
					Time:           time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				},
			},
		},
	}

	adapter := &externalStateMachineAdapter{}
	lineageService := &externalStateMachineLineage{}
	var authorizedCalls int
	handler := &externalStateMachineHandler{
		onCreditPurchasePaymentAuthorized: func(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error) {
			authorizedCalls++
			return ledgertransaction.GroupReference{TransactionGroupID: "authorized-ledger-tx-2"}, nil
		},
	}
	realizationsService := newExternalStateMachineRealizations(t, adapter, handler, lineageService)

	stateMachine, err := NewExternalCreditPurchaseStateMachine(StateMachineConfig{
		Charge:       charge,
		Adapter:      adapter,
		Realizations: realizationsService,
	})
	require.NoError(t, err)

	err = stateMachine.FireAndActivate(t.Context(), billing.TriggerAuthorized)

	require.Error(t, err)
	require.ErrorIs(t, err, payment.ErrPaymentAlreadyAuthorized)
	require.Zero(t, authorizedCalls)
	require.Zero(t, adapter.createExternalPaymentCalls)
	require.Zero(t, adapter.updateChargeCalls)
}

func TestExternalCreditPurchaseStateMachineAuthorizesAndSettlesInSingleTransition(t *testing.T) {
	// given:
	// - a payment-pending external credit-purchase charge with no payment realization
	// when:
	// - the state machine receives the paid trigger
	// then:
	// - it books authorization before settlement and persists the final charge status
	charge, handler := newAuthorizeSettleFixture(
		t,
		creditpurchase.StatusFinal,
		creditpurchase.StatusFinal,
	)
	adapter := &externalStateMachineAdapter{}
	lineageService := &externalStateMachineLineage{}
	realizationsService := newExternalStateMachineRealizations(t, adapter, handler, lineageService)

	stateMachine, err := NewExternalCreditPurchaseStateMachine(StateMachineConfig{
		Charge:       charge,
		Adapter:      adapter,
		Realizations: realizationsService,
	})
	require.NoError(t, err)

	err = stateMachine.FireAndActivate(t.Context(), billing.TriggerPaid)

	require.NoError(t, err)
	settledCharge := stateMachine.GetCharge()
	require.Equal(t, creditpurchase.StatusFinal, settledCharge.Status)
	require.NotNil(t, settledCharge.Realizations.ExternalPaymentSettlement)
	require.Equal(t, payment.StatusSettled, settledCharge.Realizations.ExternalPaymentSettlement.Status)
	require.Equal(t, "authorized-ledger-tx", settledCharge.Realizations.ExternalPaymentSettlement.Authorized.TransactionGroupID)
	require.Equal(t, "settled-ledger-tx", settledCharge.Realizations.ExternalPaymentSettlement.Settled.TransactionGroupID)
	require.Equal(t, 1, adapter.createExternalPaymentCalls)
	require.Equal(t, 1, adapter.updateExternalPaymentCalls)
	require.Equal(t, 1, adapter.updateChargeCalls)
}

func newAuthorizeSettleFixture(
	t *testing.T,
	wantAuthorizedChargeStatus creditpurchase.Status,
	wantSettledChargeStatus creditpurchase.Status,
) (creditpurchase.Charge, *externalStateMachineHandler) {
	t.Helper()

	charge := newExternalStateMachineTestCharge(creditpurchase.StatusActivePaymentPending, alpacadecimal.NewFromFloat(0.5))
	charge.Realizations.CreditGrantRealization = &ledgertransaction.TimedGroupReference{
		GroupReference: ledgertransaction.GroupReference{TransactionGroupID: "initiated-ledger-tx"},
		Time:           time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}

	handler := &externalStateMachineHandler{
		onCreditPurchasePaymentAuthorized: func(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error) {
			require.Equal(t, wantAuthorizedChargeStatus, input.Charge.Status)
			require.Nil(t, input.Charge.Realizations.ExternalPaymentSettlement)
			return ledgertransaction.GroupReference{TransactionGroupID: "authorized-ledger-tx"}, nil
		},
		onCreditPurchasePaymentSettled: func(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error) {
			require.Equal(t, wantSettledChargeStatus, input.Charge.Status)
			require.NotNil(t, input.Charge.Realizations.ExternalPaymentSettlement)
			require.Equal(t, payment.StatusAuthorized, input.Charge.Realizations.ExternalPaymentSettlement.Status)
			require.Equal(t, "authorized-ledger-tx", input.Charge.Realizations.ExternalPaymentSettlement.Authorized.TransactionGroupID)
			return ledgertransaction.GroupReference{TransactionGroupID: "settled-ledger-tx"}, nil
		},
	}

	return charge, handler
}

type externalStateMachineFixture struct {
	stateMachine   *ExternalCreditPurchaseStateMachine
	charge         creditpurchase.Charge
	adapter        *externalStateMachineAdapter
	lineageService *externalStateMachineLineage
}

func newExternalStateMachineTestMachine(
	t *testing.T,
	status creditpurchase.Status,
	costBasis alpacadecimal.Decimal,
) externalStateMachineFixture {
	t.Helper()

	charge := newExternalStateMachineTestCharge(status, costBasis)
	adapter := &externalStateMachineAdapter{}
	lineageService := &externalStateMachineLineage{}
	handler := &externalStateMachineHandler{
		onCreditPurchaseInitiated: func(ctx context.Context, charge creditpurchase.Charge) (ledgertransaction.GroupReference, error) {
			require.Equal(t, creditpurchase.StatusActivePaymentPending, charge.Status)
			require.Nil(t, charge.Realizations.CreditGrantRealization)
			return ledgertransaction.GroupReference{
				TransactionGroupID: "initiated-ledger-tx",
			}, nil
		},
	}
	realizationsService := newExternalStateMachineRealizations(t, adapter, handler, lineageService)

	lineageService.On("BackfillAdvanceLineageSegments",
		mock.Anything,
		mock.MatchedBy(func(input lineage.BackfillAdvanceLineageSegmentsInput) bool {
			return input.Namespace == charge.Namespace &&
				input.CustomerID == charge.Intent.CustomerID &&
				input.Currency == charge.Intent.Currency &&
				input.Amount.Equal(charge.Intent.CreditAmount) &&
				input.BackingTransactionGroupID != ""
		})).
		Return(nil).
		Once()

	stateMachine, err := NewExternalCreditPurchaseStateMachine(StateMachineConfig{
		Charge:       charge,
		Adapter:      adapter,
		Realizations: realizationsService,
	})
	require.NoError(t, err)

	return externalStateMachineFixture{
		stateMachine:   stateMachine,
		charge:         charge,
		adapter:        adapter,
		lineageService: lineageService,
	}
}

func newExternalStateMachineRealizations(
	t *testing.T,
	adapter creditpurchase.Adapter,
	handler creditpurchase.Handler,
	lineageService lineage.Service,
) *creditpurchaserealizations.Service {
	t.Helper()

	realizationsService, err := creditpurchaserealizations.New(creditpurchaserealizations.Config{
		Adapter: adapter,
		Handler: handler,
		Lineage: lineageService,
	})
	require.NoError(t, err)

	return realizationsService
}

type externalStateMachineTestChargeInput struct {
	status        creditpurchase.Status
	costBasis     alpacadecimal.Decimal
	creditAmount  alpacadecimal.Decimal
	initialStatus creditpurchase.InitialPaymentSettlementStatus
}

func newExternalStateMachineTestCharge(status creditpurchase.Status, costBasis alpacadecimal.Decimal) creditpurchase.Charge {
	return newExternalStateMachineTestChargeWithInput(externalStateMachineTestChargeInput{
		status:        status,
		costBasis:     costBasis,
		creditAmount:  alpacadecimal.NewFromFloat(100),
		initialStatus: creditpurchase.CreatedInitialPaymentSettlementStatus,
	})
}

func newExternalStateMachineTestChargeWithInput(input externalStateMachineTestChargeInput) creditpurchase.Charge {
	period := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}

	intent := creditpurchase.Intent{
		Intent: meta.Intent{
			Name:              "test external credits",
			CustomerID:        "customer-1",
			Currency:          currencyx.Code("USD"),
			ServicePeriod:     period,
			FullServicePeriod: period,
			BillingPeriod:     period,
		},
		CreditAmount: input.creditAmount,
		Settlement: creditpurchase.NewSettlement(creditpurchase.ExternalSettlement{
			GenericSettlement: creditpurchase.GenericSettlement{
				Currency:  currencyx.Code("USD"),
				CostBasis: input.costBasis,
			},
			InitialStatus: input.initialStatus,
		}),
	}.Normalized()

	return creditpurchase.Charge{
		ChargeBase: creditpurchase.ChargeBase{
			ManagedResource: meta.ManagedResource{
				NamespacedModel: models.NamespacedModel{
					Namespace: "test-namespace",
				},
				ManagedModel: models.ManagedModel{
					CreatedAt: period.From,
					UpdatedAt: period.From,
				},
				ID: "charge-1",
			},
			Intent: intent,
			Status: input.status,
		},
	}
}

type externalStateMachineAdapter struct {
	creditpurchase.Adapter

	updateChargeCalls int
	updatedBase       creditpurchase.ChargeBase

	createCreditGrantCalls int
	createdGrantChargeID   meta.ChargeID
	createdGrantInput      creditpurchase.CreateCreditGrantInput

	createExternalPaymentCalls int
	createdExternalPaymentID   meta.ChargeID
	createdExternalPayment     payment.ExternalCreateInput

	updateExternalPaymentCalls int
	updatedExternalPayment     payment.External
}

func (a *externalStateMachineAdapter) UpdateCharge(ctx context.Context, charge creditpurchase.ChargeBase) (creditpurchase.ChargeBase, error) {
	a.updateChargeCalls++
	a.updatedBase = charge
	return charge, nil
}

func (a *externalStateMachineAdapter) CreateCreditGrant(ctx context.Context, chargeID meta.ChargeID, input creditpurchase.CreateCreditGrantInput) (ledgertransaction.TimedGroupReference, error) {
	a.createCreditGrantCalls++
	a.createdGrantChargeID = chargeID
	a.createdGrantInput = input
	return ledgertransaction.TimedGroupReference{
		GroupReference: ledgertransaction.GroupReference{
			TransactionGroupID: input.TransactionGroupID,
		},
		Time: input.GrantedAt,
	}, nil
}

func (a *externalStateMachineAdapter) CreateExternalPayment(ctx context.Context, chargeID meta.ChargeID, input payment.ExternalCreateInput) (payment.External, error) {
	a.createExternalPaymentCalls++
	a.createdExternalPaymentID = chargeID
	a.createdExternalPayment = input
	return payment.External{
		Payment: payment.Payment{
			NamespacedID: models.NamespacedID{
				Namespace: input.Namespace,
				ID:        "external-payment-1",
			},
			ManagedModel: models.ManagedModel{
				CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				UpdatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			},
			Base: input.Base,
		},
	}, nil
}

func (a *externalStateMachineAdapter) UpdateExternalPayment(ctx context.Context, paymentSettlement payment.External) (payment.External, error) {
	a.updateExternalPaymentCalls++
	a.updatedExternalPayment = paymentSettlement
	return paymentSettlement, nil
}

type externalStateMachineHandler struct {
	creditpurchase.Handler

	onCreditPurchaseInitiated         func(ctx context.Context, charge creditpurchase.Charge) (ledgertransaction.GroupReference, error)
	onCreditPurchasePaymentAuthorized func(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error)
	onCreditPurchasePaymentSettled    func(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error)
}

func (h *externalStateMachineHandler) OnCreditPurchaseInitiated(ctx context.Context, charge creditpurchase.Charge) (ledgertransaction.GroupReference, error) {
	if h.onCreditPurchaseInitiated == nil {
		return ledgertransaction.GroupReference{}, nil
	}

	return h.onCreditPurchaseInitiated(ctx, charge)
}

func (h *externalStateMachineHandler) OnCreditPurchasePaymentAuthorized(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error) {
	if h.onCreditPurchasePaymentAuthorized == nil {
		return ledgertransaction.GroupReference{}, nil
	}

	return h.onCreditPurchasePaymentAuthorized(ctx, input)
}

func (h *externalStateMachineHandler) OnCreditPurchasePaymentSettled(ctx context.Context, input creditpurchase.PaymentEventInput) (ledgertransaction.GroupReference, error) {
	if h.onCreditPurchasePaymentSettled == nil {
		return ledgertransaction.GroupReference{}, nil
	}

	return h.onCreditPurchasePaymentSettled(ctx, input)
}

type externalStateMachineLineage struct {
	lineage.Service
	mock.Mock
}

func (l *externalStateMachineLineage) BackfillAdvanceLineageSegments(ctx context.Context, input lineage.BackfillAdvanceLineageSegmentsInput) error {
	args := l.Called(ctx, input)
	return args.Error(0)
}

var (
	_ creditpurchase.Handler = (*externalStateMachineHandler)(nil)
	_ lineage.Service        = (*externalStateMachineLineage)(nil)
)
