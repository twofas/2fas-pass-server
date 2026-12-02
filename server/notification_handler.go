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
	"io"
	"log/slog"
	"maps"
	"net/http"
	"time"

	"firebase.google.com/go/v4/messaging"
	"github.com/google/uuid"
	"github.com/gorilla/mux"

	"github.com/twofas/2fas-pass-server/server/fcm"
	"github.com/twofas/2fas-pass-server/server/notif"
)

type NotificationHandler struct {
	Logger         *slog.Logger
	FCMClient      fcm.Client
	Notifications  *notif.Service
	TTL            time.Duration
	MaxMessageSize int64
	Compatibility  Compatibility
}

const (
	fcmStatusSuccess = "success"
	fcmStatusSkipped = "skipped"
	fcmStatusFailed  = "failed"

	pushFailedMessage = "Failed to send push message"
)

type Compatibility struct {
	MinimalIOSVersion     string `json:"minimalIosVersion" env:"MINIMAL_IOS_VERSION" env-default:"1.0.0"`
	MinimalAndroidVersion int    `json:"minimalAndroidVersion" env:"MINIMAL_ANDROID_VERSION" env-default:"1"`
}

func (h *NotificationHandler) Add(writer http.ResponseWriter, request *http.Request) {
	var req PushToMobileRequest

	r := &io.LimitedReader{R: request.Body, N: h.MaxMessageSize}
	if err := json.NewDecoder(r).Decode(&req); err != nil {
		if r.N <= 0 {
			writeError(h.Logger, writer, http.StatusRequestEntityTooLarge, "Request too large")
			return
		}
		writeError(h.Logger, writer, http.StatusBadRequest, "Invalid json payload")
		return
	}
	if err := validatePushToMobileRequest(req); err != nil {
		writeError(h.Logger, writer, http.StatusBadRequest, err.Error())
		return
	}

	n := newNotification(req)

	if req.FCMToken == "" {
		// The client didn't ask for a push message.
		n.FCMStatus = fcmStatusSkipped
		h.enqueue(req.DeviceID, n)
		h.writeAddResponse(writer, n)
		return
	}

	msg, err := makeMessage(req.FCMTargetType, req.FCMToken, n.Data)
	if err != nil {
		writeError(h.Logger, writer, http.StatusBadRequest, err.Error())
		return
	}

	if req.QueueOnPushError {
		h.sendPushAndEnqueueOnError(writer, req.DeviceID, n, msg) //nolint:contextcheck // See send.
	} else {
		h.sendPush(writer, req.DeviceID, n, msg) //nolint:contextcheck // See send.
	}
}

func newNotification(req PushToMobileRequest) notif.Notification {
	notificationID := uuid.NewString()
	data := maps.Clone(req.Data)
	data["notificationId"] = notificationID
	n := notif.Notification{
		ID:   notificationID,
		Data: req.Data,
	}
	return n
}

// sendPush sends the push message and enqueues the notification.
// If sending the push message fails, the notification is not enqueued and an error is returned to the client.
func (h *NotificationHandler) sendPush(
	writer http.ResponseWriter, deviceID string, n notif.Notification, msg *messaging.Message,
) {
	if err := h.send(msg); err != nil {
		writeFCMError(h.Logger, writer, err)
		return
	}
	n.FCMStatus = fcmStatusSuccess
	h.enqueue(deviceID, n)
	h.writeAddResponse(writer, n)
}

// sendPushAndEnqueueOnError sends the push message and enqueues the notification,
// even if Firebase refused the push message. The client learns about the failed push from the response.
func (h *NotificationHandler) sendPushAndEnqueueOnError(
	writer http.ResponseWriter, deviceID string, n notif.Notification, msg *messaging.Message,
) {
	err := h.send(msg)
	if err != nil {
		h.handlePushError(writer, deviceID, n, err)
		return
	}

	n.FCMStatus = fcmStatusSuccess
	h.enqueue(deviceID, n)
	h.writeAddResponse(writer, n)
}

func (h *NotificationHandler) handlePushError(
	writer http.ResponseWriter, deviceID string, n notif.Notification, err error,
) {
	var fcmErr fcm.Error
	if !errors.As(err, &fcmErr) {
		writeFCMError(h.Logger, writer, err)
		return
	}

	n.FCMStatus = fcmStatusFailed
	n.FCMError = new(makeFCMErrorPayload(h.Logger, err, fcmErr))
	h.enqueue(deviceID, n)
	h.writeAddResponse(writer, n)
}

func (h *NotificationHandler) send(msg *messaging.Message) error {
	// We don't want to cancel push request, because client cancelled their request.
	// Hence, we use context.Background() instead of request.Context().
	resp, err := h.FCMClient.Send(context.Background(), msg)
	if err != nil {
		return err //nolint:wrapcheck // Callers need to inspect the fcm error.
	}
	h.Logger.Debug("Sent push message", slog.String("response", string(resp)))
	return nil
}

// enqueue queues the notification. Its TTL starts now.
func (h *NotificationHandler) enqueue(deviceID string, n notif.Notification) {
	n.ExpiresAt = time.Now().Add(h.TTL)
	h.Notifications.Add(deviceID, n, h.TTL)
}

// writeAddResponse writes the response for the queued notification n.
func (h *NotificationHandler) writeAddResponse(writer http.ResponseWriter, n notif.Notification) {
	response := struct {
		NotificationID string           `json:"notificationId"`
		FCMStatus      string           `json:"fcmStatus"`
		FCMError       *fcmErrorPayload `json:"fcmError,omitempty"`
	}{
		NotificationID: n.ID,
		FCMStatus:      n.FCMStatus,
		FCMError:       n.FCMError,
	}
	bb, err := json.Marshal(response)
	if err != nil {
		h.Logger.Error("Failed to marshal response", slog.Any("error", err))
		writeError(h.Logger, writer, http.StatusInternalServerError, "Internal server error")
		return
	}
	writeJSONContent(writer, http.StatusOK, bb)
}

func (h *NotificationHandler) Get(w http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	deviceID := vars["device_id"]
	notifications := h.Notifications.Get(deviceID, time.Now())
	response := struct {
		Notifications []notif.Notification `json:"notifications"`
		Compatibility Compatibility        `json:"compatibility"`
	}{
		Notifications: notifications,
		Compatibility: h.Compatibility,
	}
	bb, err := json.Marshal(response)
	if err != nil {
		writeError(h.Logger, w, http.StatusInternalServerError, "Internal server error")
		h.Logger.Error("Failed to marshal response", slog.Any("error", err))
		return
	}
	writeJSONContent(w, http.StatusOK, bb)
}

func (h *NotificationHandler) Delete(w http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	deviceID := vars["device_id"]
	notificationID := vars["notification_id"]

	ok := h.Notifications.Delete(deviceID, notificationID)
	if ok {
		writeJSONContent(w, http.StatusOK, `{"status": "deleted"}`)
	} else {
		writeError(h.Logger, w, http.StatusNotFound, "notification not found")
	}
}

func makeMessage(fcmtTargetType, fmtToken string, data map[string]string) (*messaging.Message, error) {
	tokenPushNotificationTTL := time.Minute * 3

	switch fcmtTargetType {
	case "android", "": // as Android as the default value for the field FCMTargetType.
		return &messaging.Message{
			Token: fmtToken, //nolint:staticcheck // Token is still supported.
			Android: &messaging.AndroidConfig{
				Data: data,
				TTL:  &tokenPushNotificationTTL,
			},
		}, nil
	case "ios":
		ttl := time.Now().Add(tokenPushNotificationTTL)

		return &messaging.Message{
			APNS: &messaging.APNSConfig{
				Headers: map[string]string{
					"apns-expiration": fmt.Sprintf("%d", ttl.Unix()),
				},
				Payload: &messaging.APNSPayload{
					Aps: &messaging.Aps{
						MutableContent: true,
						Sound:          "default",
						Alert: &messaging.ApsAlert{
							Title: "2FAS Pass request",
							Body:  "New request from browser",
						},
					},
					CustomData: adaptDataForIOS(data),
				},
			},
			Token: fmtToken, //nolint:staticcheck // Token is still supported.
		}, nil
	default:
		return nil, fmt.Errorf("unknown fcm target type: %q", fcmtTargetType)
	}
}

func adaptDataForIOS(m map[string]string) map[string]any {
	res := make(map[string]any, len(m))
	for k, v := range m {
		res[k] = v
	}
	return res
}

func validatePushToMobileRequest(req PushToMobileRequest) error {
	if req.DeviceID == "" {
		return fmt.Errorf("deviceID is required")
	}
	if len(req.FCMToken) > 256 {
		return fmt.Errorf("fcmToken is too long")
	}
	if len(req.DeviceID) > 256 {
		return fmt.Errorf("deviceID is too long")
	}
	if len(req.Data) == 0 {
		return fmt.Errorf("data is required")
	}
	// Max Data size is limited, because we use LimitedReader when decoding JSON.
	return nil
}

// fcmErrorPayload describes a failed push. It is used as the body of an error response and,
// for a notification queued despite the failed push, as the fcmError field of both the response
// and the queued notification.
type fcmErrorPayload = notif.FCMError

func isInvalidRequestFCMError(typ fcm.ErrorType) bool {
	switch typ { //nolint:exhaustive // There is a default case.
	case fcm.ErrorInvalidArgument, fcm.ErrorSenderIDMismatch, fcm.ErrorUnregistered:
		return true
	default:
		return false
	}
}

// makeFCMErrorPayload returns the payload describing fcmErr to the client.
// Errors which aren't caused by the request are logged and hidden behind a generic payload.
func makeFCMErrorPayload(logger *slog.Logger, err error, fcmErr fcm.Error) fcmErrorPayload {
	if isInvalidRequestFCMError(fcmErr.Typ) {
		return fcmErrorPayload{
			Error:             "Invalid request: failed to send push message",
			FirebaseError:     fcmErr.Error(),
			FirebaseErrorCode: string(fcmErr.Typ),
		}
	}
	logger.Error(pushFailedMessage,
		slog.Any("error", err),
		slog.String("fcm_error_type", string(fcmErr.Typ)))
	return fcmErrorPayload{
		Error:             pushFailedMessage,
		FirebaseError:     "internal error",
		FirebaseErrorCode: string(fcm.ErrorInternalError),
	}
}

func writeFCMError(logger *slog.Logger, w http.ResponseWriter, err error) {
	var fcmErr fcm.Error
	if !errors.As(err, &fcmErr) {
		logger.Error(pushFailedMessage, slog.Any("error", err))
		writeError(logger, w, http.StatusInternalServerError, pushFailedMessage)
		return
	}
	if !isInvalidRequestFCMError(fcmErr.Typ) {
		logger.Error(pushFailedMessage,
			slog.Any("error", err),
			slog.String("fcm_error_type", string(fcmErr.Typ)))
		writeError(logger, w, http.StatusInternalServerError, pushFailedMessage)
		return
	}
	payload := makeFCMErrorPayload(logger, err, fcmErr)

	bb, err := json.Marshal(payload)
	if err != nil {
		logger.Error("Failed to marshal response error payload", slog.Any("error", err))
		writeJSONContent(w, http.StatusInternalServerError, `{"error": "Internal server error"}`)
		return
	}
	writeJSONContent(w, http.StatusBadRequest, bb)
}
