package razorpay

import "testing"

func TestAPIErrorClassification(t *testing.T) {
	cases := []struct {
		name                                string
		err                                 APIError
		invalidMandateState, concurrentCall bool
	}{
		{"invalid_mandate_state as the reason", APIError{Reason: "invalid_mandate_state"}, true, false},
		{"invalid_mandate_state as the code, any case", APIError{Code: "INVALID_MANDATE_STATE"}, true, false},
		{"concurrent request as the reason", APIError{Reason: "concurrent_request_in_progress"}, false, true},
		{"concurrent request as the code, any case", APIError{Code: "Concurrent_Request_In_Progress"}, false, true},
		{"another bad request", APIError{HTTPStatus: 400, Code: "BAD_REQUEST_ERROR", Reason: "something_else"}, false, false},
		{"empty", APIError{}, false, false},
	}
	for _, c := range cases {
		if got := c.err.IsInvalidMandateState(); got != c.invalidMandateState {
			t.Errorf("%s: IsInvalidMandateState = %v, want %v", c.name, got, c.invalidMandateState)
		}
		if got := c.err.IsConcurrentRequest(); got != c.concurrentCall {
			t.Errorf("%s: IsConcurrentRequest = %v, want %v", c.name, got, c.concurrentCall)
		}
	}
}
