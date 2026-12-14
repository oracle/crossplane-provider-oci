/*
Copyright 2022 Upbound Inc.
*/

package controller

import (
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/crossplane/upjet/v2/pkg/controller"

	distributedautonomousdatabase "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributedautonomousdatabase"
	distributedautonomousdatabasesaddgdscontrolnode "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributedautonomousdatabasesaddgdscontrolnode"
	distributedautonomousdatabasesconfiguresharding "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributedautonomousdatabasesconfiguresharding"
	distributedautonomousdatabasesinsert "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributedautonomousdatabasesinsert"
	distributedautonomousdatabasesinsertdg "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributedautonomousdatabasesinsertdg"
	distributedautonomousdatabasesremove "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributedautonomousdatabasesremove"
	distributedautonomousdatabasesremovedg "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributedautonomousdatabasesremovedg"
	distributeddatabase "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributeddatabase"
	distributeddatabaseprivateendpoint "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributeddatabaseprivateendpoint"
	distributeddatabasesaddgdscontrolnode "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributeddatabasesaddgdscontrolnode"
	distributeddatabasesconfiguresharding "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributeddatabasesconfiguresharding"
	distributeddatabasesinsert "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributeddatabasesinsert"
	distributeddatabasesinsertdg "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributeddatabasesinsertdg"
	distributeddatabasesremove "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributeddatabasesremove"
	distributeddatabasesremovedg "github.com/oracle/provider-oci/internal/controller/cluster/distributeddatabase/distributeddatabasesremovedg"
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
