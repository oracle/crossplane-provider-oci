/*
Copyright 2022 Upbound Inc.
*/

package controller

import (
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/crossplane/upjet/v2/pkg/controller"

	childtenancy "github.com/oracle/provider-oci/internal/controller/namespaced/tenantmanagercontrolplane/childtenancy"
	subscriptionmapping "github.com/oracle/provider-oci/internal/controller/namespaced/tenantmanagercontrolplane/subscriptionmapping"
)

// Setup_tenantmanagercontrolplane creates all controllers with the supplied logger and adds them to
// the supplied manager.
func Setup_tenantmanagercontrolplane(mgr ctrl.Manager, o controller.Options) error {
	for _, setup := range []func(ctrl.Manager, controller.Options) error{
		childtenancy.Setup,
		subscriptionmapping.Setup,
	} {
		if err := setup(mgr, o); err != nil {
			return err
		}
	}
	return nil
}

// SetupGated_tenantmanagercontrolplane creates all controllers with the supplied logger and adds them to
// the supplied manager gated.
func SetupGated_tenantmanagercontrolplane(mgr ctrl.Manager, o controller.Options) error {
	for _, setup := range []func(ctrl.Manager, controller.Options) error{
		childtenancy.SetupGated,
		subscriptionmapping.SetupGated,
	} {
		if err := setup(mgr, o); err != nil {
			return err
		}
	}
	return nil
}
