package controllers

import (
	"net/url"
	"strconv"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// AlertReceiverController reports whether a receiver can be delivered to and
// finalizes deletion. Deliveries themselves are made by the alert outbox,
// which also drops the pending notifications of a deleted receiver.
type AlertReceiverController struct {
	storage storage.Storage
}

type AlertReceiverControllerOption struct {
	Storage storage.Storage
}

func NewAlertReceiverController(option *AlertReceiverControllerOption) (*AlertReceiverController, error) {
	return &AlertReceiverController{storage: option.Storage}, nil
}

func (c *AlertReceiverController) Reconcile(obj interface{}) error {
	receiver, ok := obj.(*v1.AlertReceiver)
	if !ok {
		return errors.New("failed to assert obj to *v1.AlertReceiver")
	}

	klog.V(4).Info("Reconcile alert receiver " + receiver.GetName())

	return c.sync(receiver)
}

func (c *AlertReceiverController) sync(obj *v1.AlertReceiver) error {
	id := strconv.Itoa(obj.ID)

	if obj.GetDeletionTimestamp() != "" {
		if obj.Status != nil && obj.Status.Phase == v1.AlertReceiverPhaseDELETED {
			klog.Infof("Alert receiver %s/%s already marked as deleted, removing from DB", obj.GetWorkspace(), obj.GetName())

			return errors.Wrapf(c.storage.DeleteAlertReceiver(id), "failed to delete alert receiver %s/%s",
				obj.GetWorkspace(), obj.GetName())
		}

		return c.updateStatus(obj, v1.AlertReceiverPhaseDELETED, nil)
	}

	err := validateAlertReceiver(obj.Spec)
	phase := v1.AlertReceiverPhaseREADY

	switch {
	case err != nil:
		phase = v1.AlertReceiverPhaseFAILED
	case !obj.Spec.IsEnabled():
		phase = v1.AlertReceiverPhaseDISABLED
	}

	if obj.Status != nil && obj.Status.Phase == phase && obj.Status.ErrorMessage == FormatErrorForStatus(err) {
		return nil
	}

	return c.updateStatus(obj, phase, err)
}

// validateAlertReceiver repeats the checks the database cannot make.
func validateAlertReceiver(spec *v1.AlertReceiverSpec) error {
	if spec == nil || spec.Webhook == nil {
		return errors.New("spec.webhook is required")
	}

	u, err := url.Parse(spec.Webhook.URL)
	if err != nil {
		return errors.Wrap(err, "spec.webhook.url is invalid")
	}

	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("spec.webhook.url must be an http:// or https:// URL with a host")
	}

	return nil
}

func (c *AlertReceiverController) updateStatus(obj *v1.AlertReceiver, phase v1.AlertReceiverPhase, err error) error {
	status := &v1.AlertReceiverStatus{
		Phase:              phase,
		LastTransitionTime: FormatStatusTime(),
		ErrorMessage:       FormatErrorForStatus(err),
	}

	return errors.Wrapf(c.storage.UpdateAlertReceiver(strconv.Itoa(obj.ID), &v1.AlertReceiver{Status: status}),
		"failed to update alert receiver %s/%s status", obj.GetWorkspace(), obj.GetName())
}
