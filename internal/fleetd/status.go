package fleetd

import (
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"

	"github.com/txsvc/fleetctl/internal/fleets"
)

// The values of "broker" in the answer of GET /api/v1/status.
const (
	brokerConnected   = "connected"
	brokerUnreachable = "unreachable"
)

// statusAnswer is the answer of GET /api/v1/status: whether the fleet
// service is connected to the broker, and how many devices are in each
// state.
type statusAnswer struct {
	Broker  string              `json:"broker"`
	Devices fleets.DeviceCounts `json:"devices"`
}

// registerStatus adds GET /status to the authenticated API group, for
// credentials with devices:read. broker is the connection to the broker, nil
// for a fleet service without one, which is as far from its devices as one
// whose broker is away and says unreachable too.
func registerStatus(api *echo.Group, fl *fleets.Store, broker *brokerClient) {
	api.GET("/status", func(c echo.Context) error {
		if err := apikit.RequirePermission(c, "devices", "read"); err != nil {
			return err
		}
		devices, err := fl.CountDevices(c.Request().Context())
		if err != nil {
			logrus.WithFields(logrus.Fields{
				"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
				"error":      err.Error(),
			}).Error("status read failed")
			return apikit.WriteAPIErrorWithType(c, http.StatusInternalServerError, "internal server error", "internal")
		}
		answer := statusAnswer{Broker: brokerUnreachable, Devices: devices}
		if broker != nil && broker.reachesDevices() {
			answer.Broker = brokerConnected
		}
		return c.JSON(http.StatusOK, answer)
	})
}
