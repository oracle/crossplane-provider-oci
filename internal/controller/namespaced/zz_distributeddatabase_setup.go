/*
Copyright 2022 Upbound Inc.
*/

package controller

import (
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/crossplane/upjet/v2/pkg/controller"

	distributedautonomousdatabase "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributedautonomousdatabase"
	distributedautonomousdatabasesaddgdscontrolnode "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributedautonomousdatabasesaddgdscontrolnode"
	distributedautonomousdatabasesconfiguresharding "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributedautonomousdatabasesconfiguresharding"
	distributedautonomousdatabasesinsert "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributedautonomousdatabasesinsert"
	distributedautonomousdatabasesinsertdg "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributedautonomousdatabasesinsertdg"
	distributedautonomousdatabasesremove "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributedautonomousdatabasesremove"
	distributedautonomousdatabasesremovedg "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributedautonomousdatabasesremovedg"
	distributeddatabase "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributeddatabase"
	distributeddatabaseprivateendpoint "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributeddatabaseprivateendpoint"
	distributeddatabasesaddgdscontrolnode "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributeddatabasesaddgdscontrolnode"
	distributeddatabasesconfiguresharding "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributeddatabasesconfiguresharding"
	distributeddatabasesinsert "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributeddatabasesinsert"
	distributeddatabasesinsertdg "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributeddatabasesinsertdg"
	distributeddatabasesremove "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributeddatabasesremove"
	distributeddatabasesremovedg "github.com/oracle/provider-oci/internal/controller/namespaced/distributeddatabase/distributeddatabasesremovedg"
)

// Setup_distributeddatabase creates all controllers with the supplied logger and adds them to
// the supplied manager.
func Setup_distributeddatabase(mgr ctrl.Manager, o controller.Options) error {
	for _, setup := range []func(ctrl.Manager, controller.Options) error{
		distributedautonomousdatabase.Setup,
		distributedautonomousdatabasesaddgdscontrolnode.Setup,
		distributedautonomousdatabasesconfiguresharding.Setup,
		distributedautonomousdatabasesinsert.Setup,
		distributedautonomousdatabasesinsertdg.Setup,
		distributedautonomousdatabasesremove.Setup,
		distributedautonomousdatabasesremovedg.Setup,
		distributeddatabase.Setup,
		distributeddatabaseprivateendpoint.Setup,
		distributeddatabasesaddgdscontrolnode.Setup,
		distributeddatabasesconfiguresharding.Setup,
		distributeddatabasesinsert.Setup,
		distributeddatabasesinsertdg.Setup,
		distributeddatabasesremove.Setup,
		distributeddatabasesremovedg.Setup,
	} {
		if err := setup(mgr, o); err != nil {
			return err
		}
	}
	return nil
}

// SetupGated_distributeddatabase creates all controllers with the supplied logger and adds them to
// the supplied manager gated.
func SetupGated_distributeddatabase(mgr ctrl.Manager, o controller.Options) error {
	for _, setup := range []func(ctrl.Manager, controller.Options) error{
		distributedautonomousdatabase.SetupGated,
		distributedautonomousdatabasesaddgdscontrolnode.SetupGated,
		distributedautonomousdatabasesconfiguresharding.SetupGated,
		distributedautonomousdatabasesinsert.SetupGated,
		distributedautonomousdatabasesinsertdg.SetupGated,
		distributedautonomousdatabasesremove.SetupGated,
		distributedautonomousdatabasesremovedg.SetupGated,
		distributeddatabase.SetupGated,
		distributeddatabaseprivateendpoint.SetupGated,
		distributeddatabasesaddgdscontrolnode.SetupGated,
		distributeddatabasesconfiguresharding.SetupGated,
		distributeddatabasesinsert.SetupGated,
		distributeddatabasesinsertdg.SetupGated,
		distributeddatabasesremove.SetupGated,
		distributeddatabasesremovedg.SetupGated,
	} {
		if err := setup(mgr, o); err != nil {
			return err
		}
	}
	return nil
}
