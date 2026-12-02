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
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/twofas/2fas-pass-server/server/fcm"
	"github.com/twofas/2fas-pass-server/server/notif"
)

type stubFCMClient struct {
	err error
}

func (c *stubFCMClient) Send(context.Context, *messaging.Message) (fcm.Response, error) {
	if c.err != nil {
		return "", c.err
	}
	return "ok", nil
}

// addNotificationResponse is the body of the response.
type addNotificationResponse struct {
	// NotificationID is random, so test cases don't set it.
	NotificationID string           `json:"notificationId"`
	FCMStatus      string           `json:"fcmStatus"`
	FCMError       *fcmErrorPayload `json:"fcmError"`
	// Fields of the error body returned when the notification isn't queued.
	Error             string `json:"error"`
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
		name string
		req  PushToMobileRequest
		// sendErr is the error returned by the FCM client.
		sendErr error

		expectedStatus int
		expectedResp   addNotificationResponse
		expectedQueued bool
	}{
		{
			name: "push succeeds",
			req: PushToMobileRequest{
				FCMToken: "token",
				DeviceID: deviceID,
				Data:     map[string]string{"key": "value"},
			},
			expectedStatus: http.StatusOK,
			expectedResp: addNotificationResponse{
				FCMStatus: "success",
			},
			expectedQueued: true,
		},
		{
			name: "push succeeds with queueOnPushError",
			req: PushToMobileRequest{
				FCMToken:         "token",
				DeviceID:         deviceID,
				Data:             map[string]string{"key": "value"},
				QueueOnPushError: true,
			},
			expectedStatus: http.StatusOK,
			expectedResp: addNotificationResponse{
				FCMStatus: "success",
			},
			expectedQueued: true,
		},
		{
			name: "push is skipped without fcm token",
			req: PushToMobileRequest{
				DeviceID:         deviceID,
				Data:             map[string]string{"key": "value"},
				QueueOnPushError: true,
			},
			sendErr:        makeFCMError(fcm.ErrorUnregistered),
			expectedStatus: http.StatusOK,
			expectedResp: addNotificationResponse{
				FCMStatus: "skipped",
			},
			expectedQueued: true,
		},
		{
			name: "invalid request error is queued with queueOnPushError",
			req: PushToMobileRequest{
				FCMToken:         "token",
				DeviceID:         deviceID,
				Data:             map[string]string{"key": "value"},
				QueueOnPushError: true,
			},
			sendErr:        makeFCMError(fcm.ErrorUnregistered),
			expectedStatus: http.StatusOK,
			expectedResp: addNotificationResponse{
				FCMStatus: "failed",
				FCMError:  invalidRequestError,
			},
			expectedQueued: true,
		},
		{
			name: "server side error is queued and hidden with queueOnPushError",
			req: PushToMobileRequest{
				FCMToken:         "token",
				DeviceID:         deviceID,
				Data:             map[string]string{"key": "value"},
				QueueOnPushError: true,
			},
			sendErr:        makeFCMError(fcm.ErrorQuotaExceeded),
			expectedStatus: http.StatusOK,
			expectedResp: addNotificationResponse{
				FCMStatus: "failed",
				FCMError:  hiddenError,
			},
			expectedQueued: true,
		},
		{
			name: "unclassified error is queued and hidden with queueOnPushError",
			req: PushToMobileRequest{
				FCMToken:         "token",
				DeviceID:         deviceID,
				Data:             map[string]string{"key": "value"},
				QueueOnPushError: true,
			},
			sendErr:        makeFCMError(""),
			expectedStatus: http.StatusOK,
			expectedResp: addNotificationResponse{
				FCMStatus: "failed",
				FCMError:  hiddenError,
			},
			expectedQueued: true,
		},
		{
			name: "invalid request error is not queued without queueOnPushError",
			req: PushToMobileRequest{
				FCMToken: "token",
				DeviceID: deviceID,
				Data:     map[string]string{"key": "value"},
			},
			sendErr:        makeFCMError(fcm.ErrorUnregistered),
			expectedStatus: http.StatusBadRequest,
			expectedResp: addNotificationResponse{
				Error:             "Invalid request: failed to send push message",
				FirebaseError:     "firebase says no",
				FirebaseErrorCode: "UNREGISTERED",
			},
		},
		{
			name: "server side error is not queued without queueOnPushError",
			req: PushToMobileRequest{
				FCMToken: "token",
				DeviceID: deviceID,
				Data:     map[string]string{"key": "value"},
			},
			sendErr:        makeFCMError(fcm.ErrorQuotaExceeded),
			expectedStatus: http.StatusInternalServerError,
			expectedResp: addNotificationResponse{
				Error: "Failed to send push message",
			},
		},
		{
			name: "non fcm error is not queued even with queueOnPushError",
			req: PushToMobileRequest{
				FCMToken:         "token",
				DeviceID:         deviceID,
				Data:             map[string]string{"key": "value"},
				QueueOnPushError: true,
			},
			sendErr:        errors.New("something else failed"),
			expectedStatus: http.StatusInternalServerError,
			expectedResp: addNotificationResponse{
				Error: "Failed to send push message",
			},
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

			body, err := json.Marshal(tc.req)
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
			notificationID := resp.NotificationID
			if (notificationID != "") != tc.expectedQueued {
				t.Errorf("Expected notificationId in the response: %t, got %q", tc.expectedQueued, notificationID)
			}
			tc.expectedResp.NotificationID = notificationID
			if diff := cmp.Diff(tc.expectedResp, resp); diff != "" {
				t.Errorf("Unexpected response:\n%s", diff)
			}

			var expectedQueued []notif.Notification
			if tc.expectedQueued {
				expectedQueued = []notif.Notification{{
					ID:        notificationID,
					Data:      map[string]string{"key": "value", "notificationId": notificationID},
					FCMStatus: tc.expectedResp.FCMStatus,
					FCMError:  tc.expectedResp.FCMError,
				}}
			}
			assertQueued(t, expectedQueued, notifications.Get(tc.req.DeviceID, time.Now()))
		})
	}
}

func decodeAddNotificationResponse(t *testing.T, recorder *httptest.ResponseRecorder) addNotificationResponse {
	t.Helper()

	var resp addNotificationResponse
	decoder := json.NewDecoder(recorder.Body)
	if err := decoder.Decode(&resp); err != nil {
		t.Fatal("Failed to decode response", err)
	}
	return resp
}

// assertQueued checks the queued notifications, except for their expiration time, which must be in the future.
func assertQueued(t *testing.T, expected, queued []notif.Notification) {
	t.Helper()

	for i := range queued {
		if !queued[i].ExpiresAt.After(time.Now()) {
			t.Errorf("Expected expiresAt in the future, got %s", queued[i].ExpiresAt)
		}
		queued[i].ExpiresAt = time.Time{}
	}
	if diff := cmp.Diff(expected, queued, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("Unexpected queued notifications:\n%s", diff)
	}
}
