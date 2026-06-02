package creditpurchase

import (
	"fmt"
	"slices"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/pkg/models"
)

type Status string

const (
	StatusCreated                 Status = Status(meta.ChargeStatusCreated)
	StatusActive                  Status = Status(meta.ChargeStatusActive)
	StatusActivePaymentPending    Status = "active.payment.pending"
	StatusActivePaymentAuthorized Status = "active.payment.authorized"
	StatusFinal                   Status = Status(meta.ChargeStatusFinal)
	StatusDeleted                 Status = Status(meta.ChargeStatusDeleted)
)

func (Status) Values() []string {
	return []string{
		string(StatusCreated),
		string(StatusActive),
		string(StatusActivePaymentPending),
		string(StatusActivePaymentAuthorized),
		string(StatusFinal),
		string(StatusDeleted),
	}
}

func (s Status) Validate() error {
	if !slices.Contains(s.Values(), string(s)) {
		return models.NewGenericValidationError(fmt.Errorf("invalid status: %s", s))
	}
	return nil
}

func (s Status) ToMetaChargeStatus() (meta.ChargeStatus, error) {
	if err := s.Validate(); err != nil {
		return meta.ChargeStatusCreated, err
	}

	switch s {
	case StatusCreated:
		return meta.ChargeStatusCreated, nil
	case StatusActive, StatusActivePaymentPending, StatusActivePaymentAuthorized:
		return meta.ChargeStatusActive, nil
	case StatusFinal:
		return meta.ChargeStatusFinal, nil
	case StatusDeleted:
		return meta.ChargeStatusDeleted, nil
	default:
		return meta.ChargeStatusCreated, models.NewGenericValidationError(fmt.Errorf("invalid status: %s", s))
	}
}
