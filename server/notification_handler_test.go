// SPDX-License-Identifier: BUSL-1.1
//
// Copyright © 2025 Two Factor Authentication Service, Inc.
// Licensed under the Business Source License 1.1
// See LICENSE file for full terms

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"firebase.google.com/go/v4/messaging"
	"github.com/google/go-cmp/cmp"

	"github.com/twofas/2fas-pass-server/server/fcm"
	"github.com/twofas/2fas-pass-server/server/notif"
)

type stubFCMClient struct {
	err   error
	calls int
}

func (c *stubFCMClient) Send(context.Context, *messaging.Message) (fcm.Response, error) {
	c.calls++
	if c.err != nil {
		return "", c.err
	}
	return "ok", nil
}

type addNotificationResponse struct {
	NotificationID string           `json:"notificationId"`
	FCMStatus      string           `json:"fcmStatus"`
	FCMError       *fcmErrorPayload `json:"fcmError"`
	Error          string           `json:"error"`
	// Fields of the error body returned when the push fails and the notification isn't queued.
	FirebaseError     string `json:"firebaseError"`
	FirebaseErrorCode string `json:"firebaseErrorCode"`
}

func makeFCMError(typ fcm.ErrorType) error {
	return fmt.Errorf("failed to send push message: %w", fcm.Error{
		Err: errors.New("firebase says no"),
		Typ: typ,
	})
}

func TestNotificationHandlerAdd(t *testing.T) { //nolint:funlen // This is a table test.
	t.Parallel()

	const deviceID = "device-1"

	invalidRequestError := &fcmErrorPayload{
		Error:             "Invalid request: failed to send push message",
		FirebaseError:     "firebase says no",
		FirebaseErrorCode: "UNREGISTERED",
	}
	hiddenError := &fcmErrorPayload{
		Error:             "Failed to send push message",
		FirebaseError:     "internal error",
		FirebaseErrorCode: "INTERNAL",
	}

	tests := []struct {
		name             string
		fcmToken         string
		queueOnPushError bool
		sendErr          error

		expectedStatus    int
		expectedFCMStatus string
		expectedFCMError  *fcmErrorPayload
		expectedError     string
		expectedErrorCode string
		expectedSendCalls int
		expectedQueued    bool
	}{
		{
			name:              "push succeeds",
			fcmToken:          "token",
			expectedStatus:    http.StatusOK,
			expectedFCMStatus: "success",
			expectedSendCalls: 1,
			expectedQueued:    true,
		},
		{
			name:              "push succeeds with queueOnPushError",
			fcmToken:          "token",
			queueOnPushError:  true,
			expectedStatus:    http.StatusOK,
			expectedFCMStatus: "success",
			expectedSendCalls: 1,
			expectedQueued:    true,
		},
		{
			name:              "push is skipped without fcm token",
			queueOnPushError:  true,
			sendErr:           makeFCMError(fcm.ErrorUnregistered),
			expectedStatus:    http.StatusOK,
			expectedFCMStatus: "skipped",
			expectedSendCalls: 0,
			expectedQueued:    true,
		},
		{
			name:              "invalid request error is queued with queueOnPushError",
			fcmToken:          "token",
			queueOnPushError:  true,
			sendErr:           makeFCMError(fcm.ErrorUnregistered),
			expectedStatus:    http.StatusOK,
			expectedFCMStatus: "failed",
			expectedFCMError:  invalidRequestError,
			expectedSendCalls: 1,
			expectedQueued:    true,
		},
		{
			name:              "server side error is queued and hidden with queueOnPushError",
			fcmToken:          "token",
			queueOnPushError:  true,
			sendErr:           makeFCMError(fcm.ErrorQuotaExceeded),
			expectedStatus:    http.StatusOK,
			expectedFCMStatus: "failed",
			expectedFCMError:  hiddenError,
			expectedSendCalls: 1,
			expectedQueued:    true,
		},
		{
			name:              "unclassified error is queued and hidden with queueOnPushError",
			fcmToken:          "token",
			queueOnPushError:  true,
			sendErr:           makeFCMError(""),
			expectedStatus:    http.StatusOK,
			expectedFCMStatus: "failed",
			expectedFCMError:  hiddenError,
			expectedSendCalls: 1,
			expectedQueued:    true,
		},
		{
			name:              "invalid request error is not queued without queueOnPushError",
			fcmToken:          "token",
			sendErr:           makeFCMError(fcm.ErrorUnregistered),
			expectedStatus:    http.StatusBadRequest,
			expectedError:     "Invalid request: failed to send push message",
			expectedErrorCode: "UNREGISTERED",
			expectedSendCalls: 1,
		},
		{
			name:              "server side error is not queued without queueOnPushError",
			fcmToken:          "token",
			sendErr:           makeFCMError(fcm.ErrorQuotaExceeded),
			expectedStatus:    http.StatusInternalServerError,
			expectedError:     "Failed to send push message",
			expectedSendCalls: 1,
		},
		{
			name:              "non fcm error is not queued even with queueOnPushError",
			fcmToken:          "token",
			queueOnPushError:  true,
			sendErr:           errors.New("something else failed"),
			expectedStatus:    http.StatusInternalServerError,
			expectedError:     "Failed to send push message",
			expectedSendCalls: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := &stubFCMClient{err: tc.sendErr}
			notifications := notif.New()
			h := &NotificationHandler{
				Logger:         slog.New(slog.DiscardHandler),
				FCMClient:      client,
				Notifications:  notifications,
				TTL:            time.Minute,
				MaxMessageSize: 1024,
			}

			body, err := json.Marshal(PushToMobileRequest{
				FCMToken:         tc.fcmToken,
				DeviceID:         deviceID,
				Data:             map[string]string{"key": "value"},
				QueueOnPushError: tc.queueOnPushError,
			})
			if err != nil {
				t.Fatal("Failed to marshal request", err)
			}
			recorder := httptest.NewRecorder()
			h.Add(recorder, httptest.NewRequestWithContext(
				t.Context(), http.MethodPost, "/notifications", strings.NewReader(string(body))))

			if recorder.Code != tc.expectedStatus {
				t.Fatalf("Expected status %d, got %d: %s", tc.expectedStatus, recorder.Code, recorder.Body.String())
			}
			resp := decodeAddNotificationResponse(t, recorder)

			if resp.FCMStatus != tc.expectedFCMStatus {
				t.Errorf("Expected fcmStatus %q, got %q", tc.expectedFCMStatus, resp.FCMStatus)
			}
			if diff := cmp.Diff(tc.expectedFCMError, resp.FCMError); diff != "" {
				t.Errorf("Unexpected fcmError:\n%s", diff)
			}
			if resp.Error != tc.expectedError {
				t.Errorf("Expected error %q, got %q", tc.expectedError, resp.Error)
			}
			if resp.FirebaseErrorCode != tc.expectedErrorCode {
				t.Errorf("Expected firebaseErrorCode %q, got %q", tc.expectedErrorCode, resp.FirebaseErrorCode)
			}
			if client.calls != tc.expectedSendCalls {
				t.Errorf("Expected %d push attempts, got %d", tc.expectedSendCalls, client.calls)
			}

			assertQueued(t, notifications.Get(deviceID, time.Now()), tc.expectedQueued, resp.NotificationID,
				tc.expectedFCMStatus, tc.expectedFCMError)
		})
	}
}

func decodeAddNotificationResponse(t *testing.T, recorder *httptest.ResponseRecorder) addNotificationResponse {
	t.Helper()

	// Body must be a single JSON document.
	var resp addNotificationResponse
	decoder := json.NewDecoder(recorder.Body)
	if err := decoder.Decode(&resp); err != nil {
		t.Fatal("Failed to decode response", err)
	}
	if decoder.More() {
		t.Fatal("Response contains more than one JSON document")
	}
	return resp
}

func assertQueued(
	t *testing.T, queued []notif.Notification, expectedQueued bool,
	notificationID, fcmStatus string, fcmErr *fcmErrorPayload,
) {
	t.Helper()

	if !expectedQueued {
		if len(queued) != 0 {
			t.Fatalf("Expected no queued notifications, got %v", queued)
		}
		return
	}
	if len(queued) != 1 {
		t.Fatalf("Expected 1 queued notification, got %v", queued)
	}
	if notificationID == "" || queued[0].ID != notificationID {
		t.Errorf("Expected queued notification %q, got %q", notificationID, queued[0].ID)
	}
	if queued[0].FCMStatus != fcmStatus {
		t.Errorf("Expected fcmStatus %q of the queued notification, got %q", fcmStatus, queued[0].FCMStatus)
	}
	if diff := cmp.Diff(fcmErr, queued[0].FCMError); diff != "" {
		t.Errorf("Unexpected fcmError of the queued notification:\n%s", diff)
	}
}
