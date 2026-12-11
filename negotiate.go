// Negotiate — POST Proposal, extract price + tokens.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	fhttp "github.com/bogdanfinn/fhttp"
)

type graphqlBody struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables,omitempty"`
}

type negotiateEnvelope struct {
	Data struct {
		Session struct {
			Negotiate struct {
				Typename string `json:"__typename"`
				Result   struct {
					Typename       string          `json:"__typename"`
					PollAfter      int             `json:"pollAfter"`
					QueueToken     string          `json:"queueToken"`
					CheckpointData string          `json:"checkpointData"`
					RedirectURL    string          `json:"redirectUrl"`
					PollURL        string          `json:"pollUrl"`
					BuyerProposal  json.RawMessage `json:"buyerProposal"`
					SellerProposal json.RawMessage `json:"sellerProposal"`
				} `json:"result"`
				Errors []struct {
					Code                string `json:"code"`
					NonLocalizedMessage string `json:"nonLocalizedMessage"`
					LocalizedMessage    string `json:"localizedMessage"`
				} `json:"errors"`
			} `json:"negotiate"`
		} `json:"session"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

type negotiateResult struct {
	Price          Money
	PriceSource    string
	CheckpointData string
	QueueToken     string
	Throttled      bool
	PollAfter      int
	Challenge      bool
	RedirectURL    string
	Warn           string
	Raw            []byte
}

func postGraphQL(ctx context.Context, s *CheckSession, query string, vars map[string]any) ([]byte, int, error) {
	body := graphqlBody{Query: query, Variables: vars}
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, 0, err
	}

	url := s.ShopBase + "/checkouts/internal/graphql"
	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodPost, url, bytes.NewReader(buf))
	if err != nil {
		return nil, 0, err
	}
	setXHRHeaders(req)
	req.Header.Set("Origin", s.ShopBase)
	req.Header.Set("Referer", s.ShopBase+"/checkouts/")

	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return raw, resp.StatusCode, nil
}

func parseNegotiate(raw []byte) negotiateResult {
	r := negotiateResult{Raw: raw}
	var env negotiateEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		r.Warn = "unmarshal: " + err.Error()
		return r
	}
	if len(env.Errors) > 0 {
		r.Warn = "top_graphql: " + env.Errors[0].Message
		return r
	}
	n := env.Data.Session.Negotiate

	switch n.Result.Typename {
	case "NegotiationResultAvailable":
		r.CheckpointData = n.Result.CheckpointData
		r.QueueToken = n.Result.QueueToken
		if len(n.Result.SellerProposal) > 0 {
			var sp proposalPriceFields
			if err := json.Unmarshal(n.Result.SellerProposal, &sp); err == nil {
				if m, src, ok := pickFromProposal(sp); ok {
					r.Price, r.PriceSource = m, "seller."+src
					return r
				}
			}
		}
		if len(n.Result.BuyerProposal) > 0 {
			var bp proposalPriceFields
			if err := json.Unmarshal(n.Result.BuyerProposal, &bp); err == nil {
				if m, src, ok := pickFromProposal(bp); ok {
					r.Price, r.PriceSource = m, "buyer."+src
					return r
				}
			}
		}
		r.Warn = "no_price_in_proposal"
	case "Throttled":
		r.Throttled = true
		r.PollAfter = n.Result.PollAfter
		if r.PollAfter <= 0 {
			r.PollAfter = 2
		}
		r.QueueToken = n.Result.QueueToken
		r.Warn = fmt.Sprintf("throttled_poll_%ds", r.PollAfter)
	case "CheckpointDenied":
		r.Challenge = true
		r.RedirectURL = n.Result.RedirectURL
		r.Warn = "checkpoint_denied"
	case "NegotiationResultFailed":
		msg := "negotiation_failed"
		if len(n.Errors) > 0 {
			msg = firstNonEmpty(n.Errors[0].Code, n.Errors[0].NonLocalizedMessage, n.Errors[0].LocalizedMessage)
		}
		r.Warn = msg
	case "SubmittedForCompletion":
		r.Warn = "already_submitted"
	default:
		r.Warn = "unknown_negotiate:" + n.Result.Typename
	}
	return r
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
