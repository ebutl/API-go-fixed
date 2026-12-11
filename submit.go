// Submit — POST SubmitForCompletion, classify receipt.
package main

import (
	"context"
	"encoding/json"
	"fmt"
)

type submitEnvelope struct {
	Data struct {
		Submit struct {
			Typename    string          `json:"__typename"`
			Reason      string          `json:"reason"`
			PollAfter   int             `json:"pollAfter"`
			QueueToken  string          `json:"queueToken"`
			PollURL     string          `json:"pollUrl"`
			RedirectURL string          `json:"redirectUrl"`
			Receipt     json.RawMessage `json:"receipt"`
			Errors      []struct {
				Code                string `json:"code"`
				NonLocalizedMessage string `json:"nonLocalizedMessage"`
				LocalizedMessage    string `json:"localizedMessage"`
			} `json:"errors"`
		} `json:"submitForCompletion"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

type receiptInfo struct {
	Typename        string `json:"__typename"`
	ID              string `json:"id"`
	Token           string `json:"token"`
	OrderStatusPage string `json:"orderStatusPageUrl"`
	PollDelay       int    `json:"pollDelay"`
	OrderIdentity   struct {
		ID              string `json:"id"`
		BuyerIdentifier string `json:"buyerIdentifier"`
	} `json:"orderIdentity"`
	PurchaseOrder *struct {
		TotalAmountToPay *moneyValueConstraint `json:"totalAmountToPay"`
	} `json:"purchaseOrder"`
	PaymentDetails *struct {
		PaymentCardBrand         string                `json:"paymentCardBrand"`
		CreditCardLastFourDigits string                `json:"creditCardLastFourDigits"`
		PaymentGateway           string                `json:"paymentGateway"`
		FinancialPendingReason   string                `json:"financialPendingReason"`
		PaymentDescriptor        string                `json:"paymentDescriptor"`
		PaymentAmount            *moneyValueConstraint `json:"paymentAmount"`
	} `json:"paymentDetails"`
	ProcessingError *struct {
		Typename            string `json:"__typename"`
		Code                string `json:"code"`
		MessageUntranslated string `json:"messageUntranslated"`
	} `json:"processingError"`
}

func runSubmit(ctx context.Context, s *CheckSession, input map[string]any) ([]byte, int, error) {
	vars := map[string]any{
		"input":        input,
		"attemptToken": s.AttemptToken,
	}
	return postGraphQL(ctx, s, mutationSubmit, vars)
}

func classifySubmit(s *CheckSession, raw []byte) (status, reason, rawStatus string, receipt *receiptInfo) {
	if len(raw) == 0 {
		return "ERROR", "empty_response", "", nil
	}
	var env submitEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return "PARSE_ERROR", "unmarshal: " + err.Error(), "", nil
	}
	if len(env.Errors) > 0 {
		return "ERROR", "graphql: " + env.Errors[0].Message, "", nil
	}
	sub := env.Data.Submit
	rawStatus = sub.Typename

	switch sub.Typename {
	case "SubmitSuccess", "SubmitAlreadyAccepted", "SubmittedForCompletion":
		var ri receiptInfo
		if len(sub.Receipt) > 0 {
			_ = json.Unmarshal(sub.Receipt, &ri)
		}
		receipt = &ri
		switch ri.Typename {
		case "ProcessedReceipt":
			if ri.PurchaseOrder != nil && ri.PurchaseOrder.TotalAmountToPay != nil {
				if m, ok := ri.PurchaseOrder.TotalAmountToPay.ToMoney(); ok {
					s.Price, s.PriceSource = m, "receipt.totalAmountToPay"
				}
			} else if ri.PaymentDetails != nil && ri.PaymentDetails.PaymentAmount != nil {
				if m, ok := ri.PaymentDetails.PaymentAmount.ToMoney(); ok {
					s.Price, s.PriceSource = m, "receipt.paymentAmount"
				}
			}
			return "LIVE", "", rawStatus, receipt
		case "FailedReceipt":
			if ri.ProcessingError != nil {
				reason = firstNonEmpty(
					ri.ProcessingError.Code,
					ri.ProcessingError.MessageUntranslated,
					ri.ProcessingError.Typename,
				)
			}
			if reason == "" {
				reason = "failed_receipt"
			}
			return "DECLINED", reason, rawStatus, receipt
		case "ActionRequiredReceipt":
			return "3DS", "action_required", rawStatus, receipt
		case "ProcessingReceipt", "WaitingReceipt":
			return "PENDING", "", rawStatus, receipt
		}
		return "UNKNOWN_RECEIPT", "receipt_" + ri.Typename, rawStatus, receipt

	case "SubmitRejected":
		msg := "rejected"
		if len(sub.Errors) > 0 {
			msg = firstNonEmpty(sub.Errors[0].Code, sub.Errors[0].NonLocalizedMessage, sub.Errors[0].LocalizedMessage)
		}
		return "ERROR", msg, rawStatus, nil

	case "Throttled":
		return "RETRY", fmt.Sprintf("throttled_%ds", sub.PollAfter), rawStatus, nil

	case "CheckpointDenied":
		return "CHALLENGE", sub.RedirectURL, rawStatus, nil

	case "SubmitFailed":
		return "ERROR", firstNonEmpty(sub.Reason, "submit_failed"), rawStatus, nil
	}
	return "UNKNOWN", sub.Typename, rawStatus, nil
}
