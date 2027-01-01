package mq

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

// PayloadFormat indicates the format of an MQTT v5.0 PUBLISH payload.
type PayloadFormat uint8

// Payload format indicators
const (
	PayloadFormatBytes PayloadFormat = 0
	PayloadFormatUTF8  PayloadFormat = 1
)

// UserProperty represents a single MQTT v5.0 User Property key-value pair.
type UserProperty struct {
	Key   string
	Value string
}

// Properties represents MQTT v5.0 properties for messages.
//
// All fields are optional and only used when the protocol version is 5.0.
// For MQTT v3.1.1 connections, properties are ignored.
//
// Common properties for application use:
//   - ContentType: MIME type of the payload (e.g., "application/json")
//   - ResponseTopic: Topic for response messages in request/response pattern
//   - CorrelationData: Correlation data for matching requests with responses
//   - UserProperties: Application-specific key-value pairs
//   - MessageExpiry: Message expiry interval in seconds
type Properties struct {
	// ContentType specifies the MIME content type of the message payload.
	// Example: "application/json", "text/plain", "application/octet-stream"
	ContentType string

	// ResponseTopic specifies the topic for response messages.
	// Used in request/response messaging patterns.
	ResponseTopic string

	// CorrelationData is used to correlate request and response messages.
	// Typically used with ResponseTopic for request/response patterns.
	CorrelationData []byte

	// MessageExpiry specifies the message expiry interval in seconds.
	// If set, the message will be discarded if not delivered within this time.
	MessageExpiry *uint32

	// PayloadFormat indicates the format of the payload.
	// 0 = unspecified bytes (default)
	// 1 = UTF-8 encoded character data
	PayloadFormat *PayloadFormat

	// SubscriptionIdentifier contains the subscription identifier(s) that matched
	// this message. Only present in received messages when the server supports
	// subscription identifiers and the subscription was created with an ID.
	// This is a receive-only property. If set when publishing, it will be silently
	// ignored and not sent to the server.
	SubscriptionIdentifier []uint32

	// ReasonString contains a human-readable explanation from the server.
	// Typically used for diagnostic purposes when operations fail or behave
	// unexpectedly. Common in error responses and server notifications.
	// This is a receive-only property. If set when publishing, it will be silently
	// ignored and not sent to the server.
	ReasonString string

	// WillDelayInterval specifies the delay in seconds before the Will Message is sent.
	// If the connection is re-established before this time, the Will Message is not sent.
	WillDelayInterval *uint32

	// SessionExpiryInterval specifies the session expiry interval in seconds.
	// Used in DISCONNECT packets to update the expiry interval.
	SessionExpiryInterval *uint32

	// UserProperties contains application-specific properties as key-value pairs.
	// These can be used to pass custom metadata with messages.
	// When duplicate keys are present in a received packet, this map holds the last
	// value for each key; use UserPropertyList to inspect all pairs in wire order.
	UserProperties map[string]string

	// UserPropertyList contains application-specific properties in wire order,
	// preserving duplicate keys as allowed by MQTT v5.0.
	UserPropertyList []UserProperty
}

func (p *Properties) clone() *Properties {
	if p == nil {
		return nil
	}
	cp := *p
	cp.CorrelationData = bytes.Clone(p.CorrelationData)
	cp.SubscriptionIdentifier = slices.Clone(p.SubscriptionIdentifier)
	cp.UserProperties = maps.Clone(p.UserProperties)
	cp.UserPropertyList = slices.Clone(p.UserPropertyList)
	if p.MessageExpiry != nil {
		v := *p.MessageExpiry
		cp.MessageExpiry = &v
	}
	if p.PayloadFormat != nil {
		v := *p.PayloadFormat
		cp.PayloadFormat = &v
	}
	if p.WillDelayInterval != nil {
		v := *p.WillDelayInterval
		cp.WillDelayInterval = &v
	}
	if p.SessionExpiryInterval != nil {
		v := *p.SessionExpiryInterval
		cp.SessionExpiryInterval = &v
	}
	return &cp
}

// NewProperties creates a new Properties instance with initialized maps.
func NewProperties() *Properties {
	return &Properties{
		UserProperties: make(map[string]string),
	}
}

// SetUserProperty adds or updates a user property.
func (p *Properties) SetUserProperty(key, value string) {
	if p.UserProperties == nil {
		p.UserProperties = make(map[string]string)
	}
	p.UserProperties[key] = value

	// Replace the first entry for key in place and drop any later duplicates,
	// or append if key is not present yet.
	updated := false
	n := 0
	for _, up := range p.UserPropertyList {
		if up.Key == key {
			if updated {
				continue
			}
			up.Value = value
			updated = true
		}
		p.UserPropertyList[n] = up
		n++
	}
	p.UserPropertyList = p.UserPropertyList[:n]
	if !updated {
		p.UserPropertyList = append(p.UserPropertyList, UserProperty{Key: key, Value: value})
	}
}

// AddUserProperty appends a user property key-value pair, preserving insertion
// order and allowing duplicate keys as permitted by MQTT v5.0.
func (p *Properties) AddUserProperty(key, value string) {
	appendUserProperty(&p.UserPropertyList, &p.UserProperties, key, value)
}

func appendUserProperty(list *[]UserProperty, m *map[string]string, key, value string) {
	if *m == nil {
		*m = make(map[string]string)
	}
	(*m)[key] = value
	*list = append(*list, UserProperty{Key: key, Value: value})
}

// GetUserProperty retrieves a user property value.
// Returns empty string if the property doesn't exist.
func (p *Properties) GetUserProperty(key string) string {
	if p.UserProperties != nil {
		if v, ok := p.UserProperties[key]; ok {
			return v
		}
	}
	for _, v := range slices.Backward(p.UserPropertyList) {
		if v.Key == key {
			return v.Value
		}
	}
	return ""
}

// maxFieldLength is the maximum length of an MQTT 2-byte length-prefixed string or binary data (65,535 bytes).
const maxFieldLength = 65535

// validateMQTTString checks that s fits in an MQTT 2-byte length-prefixed UTF-8 string
// and contains no null bytes or invalid UTF-8 ([MQTT-1.5.4-1], [MQTT-1.5.4-2]).
func validateMQTTString(label, s string) error {
	if len(s) > maxFieldLength {
		return fmt.Errorf("%s length %d exceeds maximum %d", label, len(s), maxFieldLength)
	}
	if strings.Contains(s, "\x00") {
		return fmt.Errorf("%s contains null byte which is not allowed", label)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s is not valid UTF-8", label)
	}
	return nil
}

// validatePropertiesFieldLengths verifies that length-prefixed string and binary fields
// conform to MQTT string rules and the 16-bit length prefix maximum of 65,535 bytes.
func validatePropertiesFieldLengths(props *Properties) error {
	if props == nil {
		return nil
	}
	if err := validateMQTTString("content type", props.ContentType); err != nil {
		return err
	}
	if err := validateMQTTString("response topic", props.ResponseTopic); err != nil {
		return err
	}
	if strings.ContainsAny(props.ResponseTopic, "+#") {
		return fmt.Errorf("response topic must not contain wildcard characters")
	}
	if err := validateMQTTString("reason string", props.ReasonString); err != nil {
		return err
	}
	if len(props.CorrelationData) > maxFieldLength {
		return fmt.Errorf("correlation data length %d exceeds maximum %d", len(props.CorrelationData), maxFieldLength)
	}
	return validateUserProperties("", props.UserPropertyList, props.UserProperties)
}

// validateUserProperties checks that all user property keys and values are valid MQTT UTF-8 strings.
func validateUserProperties(prefix string, list []UserProperty, m map[string]string) error {
	label := "user property"
	if prefix != "" {
		label = prefix + " user property"
	}
	for _, up := range list {
		if err := validateMQTTString(label+" key", up.Key); err != nil {
			return err
		}
		if err := validateMQTTString(label+" value", up.Value); err != nil {
			return err
		}
	}
	for k, v := range m {
		if err := validateMQTTString(label+" key", k); err != nil {
			return err
		}
		if err := validateMQTTString(label+" value", v); err != nil {
			return err
		}
	}
	return nil
}
