package sourceprotocol

import (
	"strings"
	"sync"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// A broker accepts only one socket for a registered device ID. Reserve it before CONNECT
// so probes, credential rotation and concurrent watches cannot evict the active reader.
var mqttDevices sync.Map
var mqttWatchPublishers sync.Map // sourceConnectionKey -> active mqtt.Client

func reserveMQTTDevice(host, id string) (func(), bool) {
	key := [2]string{strings.ToLower(host), id}
	if _, used := mqttDevices.LoadOrStore(key, true); used {
		return nil, false
	}
	return sync.OnceFunc(func() { mqttDevices.Delete(key) }), true
}

type deviceMQTTClient struct {
	mqtt.Client
	release func()
}

func (c *deviceMQTTClient) Disconnect(wait uint) { defer c.release(); c.Client.Disconnect(wait) }
