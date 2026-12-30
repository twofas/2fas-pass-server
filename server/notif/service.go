// SPDX-License-Identifier: BUSL-1.1
//
// Copyright © 2025 Two Factor Authentication Service, Inc.
// Licensed under the Business Source License 1.1
// See LICENSE file for full terms

package notif

import (
	"slices"
	"sync"
	"time"

	"github.com/jellydator/ttlcache/v3"
)

type device struct {
	Notifications []Notification
	Mtx           *sync.Mutex
}

func (d *device) appendNotification(n Notification) {
	d.Mtx.Lock()
	defer d.Mtx.Unlock()
	d.Notifications = slices.DeleteFunc(d.Notifications, func(n2 Notification) bool {
		return n2.ID == n.ID
	})
	d.Notifications = append(d.Notifications, n)
}

func (d *device) getNotifications() []Notification {
	d.Mtx.Lock()
	defer d.Mtx.Unlock()
	return append([]Notification{}, d.Notifications...)
}

type Notification struct {
	ID        string            `json:"id,omitempty"`
	Data      map[string]string `json:"data,omitempty"`
	ExpiresAt time.Time         `json:"expiresAt"`
	// FCMStatus tells whether the push message for the notification was sent:
	// "pending", "success", "skipped" or "failed".
	FCMStatus string `json:"fcmStatus,omitempty"`
	// FCMError is set if the notification was queued even though sending its push message failed.
	FCMError *FCMError `json:"fcmError,omitempty"`
}

// FCMError describes a failed push message.
type FCMError struct {
	Error             string `json:"error"`
	FirebaseError     string `json:"firebaseError"`
	FirebaseErrorCode string `json:"firebaseErrorCode"`
}

// Service stores notifications in memory.
type Service struct {
	m *ttlcache.Cache[string, *device]
}

type Config struct{}

func New() *Service {
	s := &Service{
		m: ttlcache.New[string, *device](),
	}
	go s.m.Start()
	return s
}

func (s *Service) Add(deviceID string, n Notification, ttl time.Duration) {
	v, _ := s.m.GetOrSet(deviceID, &device{
		Mtx: &sync.Mutex{},
	}, ttlcache.WithTTL[string, *device](ttl))
	d := v.Value()
	d.appendNotification(n)
	s.m.Touch(deviceID)
}

func (s *Service) Get(deviceID string, now time.Time) []Notification {
	v := s.m.Get(deviceID)
	if v == nil {
		return nil
	}
	d := v.Value()
	notifs := d.getNotifications()
	return slices.DeleteFunc(notifs, func(n Notification) bool {
		return now.After(n.ExpiresAt)
	})
}

// deleteExpired is not exported, and it is only used in the tests.
func (s *Service) deleteExpired() {
	s.m.DeleteExpired()
}

func (s *Service) Delete(deviceID, notificationID string) bool {
	v := s.m.Get(deviceID)
	if v == nil {
		return false
	}

	d := v.Value()
	return d.deleteNotification(notificationID)
}

// UpdateFCMStatus sets the result of the push message of a queued notification.
// The notification keeps its place in the queue and its expiration time.
// It does nothing and returns false if the notification isn't queued, for example because it was deleted.
func (s *Service) UpdateFCMStatus(deviceID, notificationID, status string, fcmErr *FCMError) bool {
	v := s.m.Get(deviceID)
	if v == nil {
		return false
	}
	return v.Value().updateFCMStatus(notificationID, status, fcmErr)
}

func (d *device) updateFCMStatus(id, status string, fcmErr *FCMError) bool {
	d.Mtx.Lock()
	defer d.Mtx.Unlock()

	i := slices.IndexFunc(d.Notifications, func(n Notification) bool {
		return n.ID == id
	})
	if i == -1 {
		return false
	}
	d.Notifications[i].FCMStatus = status
	d.Notifications[i].FCMError = fcmErr
	return true
}

func (d *device) deleteNotification(id string) bool {
	d.Mtx.Lock()
	defer d.Mtx.Unlock()

	previousLen := len(d.Notifications)
	d.Notifications = slices.DeleteFunc(d.Notifications, func(n Notification) bool {
		return n.ID == id
	})
	return len(d.Notifications) != previousLen
}
