// Local Fleet management and authenticated peer operations for Tier0 Edge.
export const fleetOperations = [
  {
    "name": "connectionCollectionsSave",
    "suffix": "/fleet/connection/collections/save",
    "request": "FleetV2CollectionScopeSave",
    "summary": "Select Edge Collections authorized for synchronization. Unselected Collections remain local; queued events keep their original destinations.",
    "visibility": "internal",
    "handler": "fleetV2ConnectionCollectionsSave",
    "sessionOnly": false,
    "resourceId": 177
  },
  {
    "name": "connectionAccessGet",
    "suffix": "/fleet/connection/access/get",
    "request": "FleetV2CurrentRequest",
    "summary": "Read Edge-owned remote access policy",
    "visibility": "internal",
    "handler": "fleetV2ConnectionAccessGet",
    "sessionOnly": false,
    "resourceId": 177
  },
  {
    "name": "connectionAccessSave",
    "suffix": "/fleet/connection/access/save",
    "request": "FleetV2AccessSave",
    "summary": "Update Edge-owned SSH, metadata and remote Control permissions with revision checking",
    "visibility": "internal",
    "handler": "fleetV2ConnectionAccessSave",
    "sessionOnly": false,
    "resourceId": 177
  },
  {
    "name": "alarmsLocalRulesGet",
    "suffix": "/fleet/alarms/local/rules/get",
    "request": "FleetV2LocalAlarmRulesGetRequest",
    "summary": "Read locally applied alarm rules for one Source or Stream",
    "visibility": "internal",
    "handler": "fleetV2AlarmsLocalRulesGet",
    "sessionOnly": true,
    "resourceId": 3310
  },
  {
    "name": "alarmsLocalRulesPut",
    "suffix": "/fleet/alarms/local/rules/put",
    "request": "FleetV2LocalAlarmRuleRequest",
    "summary": "Apply a validated alarm rule for one local Source or Stream",
    "visibility": "internal",
    "handler": "fleetV2AlarmsLocalRulesPut",
    "sessionOnly": true,
    "resourceId": 3311
  },
  {
    "name": "alarmsLocalRecordsList",
    "suffix": "/fleet/alarms/local/records/list",
    "request": "FleetV2LocalAlarmListRequest",
    "summary": "List local point alarm instances for one Stream",
    "visibility": "internal",
    "handler": "fleetV2AlarmsLocalRecordsList",
    "sessionOnly": true,
    "resourceId": 3310
  },
  {
    "name": "alarmsLocalRecordsAck",
    "suffix": "/fleet/alarms/local/records/ack",
    "request": "FleetV2LocalAlarmAckRequest",
    "summary": "Acknowledge a local point alarm instance",
    "visibility": "internal",
    "handler": "fleetV2AlarmsLocalRecordsAck",
    "sessionOnly": true,
    "resourceId": 3311
  },
  {
    "name": "localStorageGet",
    "suffix": "/fleet/connection/storage/get",
    "request": "FleetV2StorageRequest",
    "summary": "Read local Collection synchronization status",
    "visibility": "internal",
    "handler": "fleetV2LocalStorageGet",
    "sessionOnly": false,
    "resourceId": 212
  },
  {
    "name": "collectionSyncCatalog",
    "suffix": "/fleet/collection-sync/catalog",
    "request": "FleetV2CollectionSyncRequest",
    "summary": "Read native Edge Collections and storage definition status: catalog",
    "visibility": "internal",
    "handler": "fleetV2CollectionSyncCatalog",
    "sessionOnly": false,
    "resourceId": 170
  },
  {
    "name": "controlGrantsCatalog",
    "suffix": "/fleet/control-grants/catalog",
    "request": "FleetV2CurrentRequest",
    "summary": "Read local published Controls available for explicit center authorization",
    "visibility": "internal",
    "handler": "fleetV2ControlGrantsCatalog",
    "sessionOnly": false,
    "resourceId": 177
  },
  {
    "name": "controlGrantsGet",
    "suffix": "/fleet/control-grants/get",
    "request": "FleetV2ControlGrant",
    "summary": "Read local Edge authorization for a published Control",
    "visibility": "internal",
    "handler": "fleetV2ControlGrantsGet",
    "sessionOnly": false,
    "resourceId": 177
  },
  {
    "name": "controlGrantsSave",
    "suffix": "/fleet/control-grants/save",
    "request": "FleetV2ControlGrant",
    "summary": "Authorize or revoke center Control execution with fixed capability, parameter limits and rate",
    "visibility": "internal",
    "handler": "fleetV2ControlGrantsSave",
    "sessionOnly": false,
    "resourceId": 177
  },
  {
    "name": "currentGet",
    "suffix": "/fleet/current/get",
    "request": "FleetV2CurrentRequest",
    "summary": "Read this installation identity",
    "visibility": "internal",
    "handler": "fleetV2CurrentGet",
    "sessionOnly": false,
    "resourceId": 173
  },
  {
    "name": "connectionUsers",
    "suffix": "/fleet/connection/users",
    "request": "FleetV2CurrentRequest",
    "summary": "Read users mapped from the connected center without credentials",
    "visibility": "internal",
    "handler": "fleetV2ConnectionUsers",
    "sessionOnly": false,
    "resourceId": 110
  },
  {
    "name": "connectionReconnect",
    "suffix": "/fleet/connection/reconnect",
    "request": "FleetV2Reconnect",
    "summary": "Retry the current Edge registration without changing credentials or access permissions",
    "visibility": "internal",
    "handler": "fleetV2ConnectionReconnect",
    "sessionOnly": true,
    "resourceId": 177
  },
  {
    "name": "connectionConfigure",
    "suffix": "/fleet/connection/configure",
    "request": "FleetV2Configure",
    "summary": "Register this installation with a trusted HTTPS center",
    "visibility": "internal",
    "handler": "fleetV2ConnectionConfigure",
    "sessionOnly": false,
    "resourceId": 177
  }
];

export const fleetNodeOperations = [];

export const fleetPeerOperations = [
  [
    "fleetNodeInfrastructureSnapshot",
    "/infrastructure/snapshot",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeInfrastructureDetail",
    "/infrastructure/detail",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeInfrastructureLogs",
    "/infrastructure/logs",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeInfrastructureRestart",
    "/infrastructure/restart",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeInfrastructureRuntime",
    "/infrastructure/runtime",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeStorageGet",
    "/storage/get",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeStorageDefinition",
    "/storage/definition",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeStorageTarget",
    "/storage/target",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeCollectionsCatalog",
    "/collections/catalog",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeUsersApply",
    "/users/apply",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeRuntimeExecute",
    "/runtime/execute",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeCapabilitiesGet",
    "/capabilities/get",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeAlarmsRulesGet",
    "/alarms/rules/get",
    "FleetV2TransportRequest"
  ],
  [
    "fleetNodeAlarmsRulesPut",
    "/alarms/rules/put",
    "FleetV2TransportRequest"
  ]
];

export const fleetSchemas = {
  "FleetV2Envelope": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "code": {
        "type": "integer"
      },
      "msg": {
        "type": "string"
      },
      "requestId": {
        "type": "string"
      },
      "data": {},
      "error": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "code": {
            "type": "string"
          },
          "stage": {
            "type": "string"
          },
          "message": {
            "type": "string"
          },
          "repair": {
            "type": "string"
          },
          "path": {
            "type": "string"
          },
          "reason": {
            "type": "string"
          },
          "field": {
            "type": "string"
          },
          "details": {
            "type": "array",
            "items": {
              "type": "object",
              "additionalProperties": false,
              "properties": {
                "path": {
                  "type": "string"
                }
              },
              "required": [
                "path"
              ]
            }
          }
        },
        "required": [
          "code"
        ],
        "description": "Optional failure details. Known Source failures use HTTP 422 and fixed safe stage/message/repair; path/reason are emitted only for known matching validation categories. No upstream body, credential, SQL or automatic retry guarantee is included."
      }
    },
    "required": [
      "code",
      "msg",
      "requestId",
      "data"
    ]
  },
  "FleetV2CollectionScopeSave": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "mode": {
        "type": "string",
        "enum": [
          "all",
          "selected"
        ]
      },
      "collectionIds": {
        "type": "array",
        "items": {
          "type": "string",
          "minLength": 1,
          "maxLength": 128
        },
        "maxItems": 2000,
        "uniqueItems": true
      },
      "expectedRevision": {
        "type": "integer",
        "minimum": 0
      }
    },
    "required": [
      "mode",
      "collectionIds",
      "expectedRevision"
    ]
  },
  "FleetV2CurrentRequest": {
    "type": "object",
    "additionalProperties": false,
    "properties": {},
    "required": []
  },
  "FleetV2AccessSave": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "allowControl": {
        "type": "boolean",
        "description": "Optional; omission preserves the saved value. New and legacy installations default to false. Does not cancel admitted actions or block result queries."
      },
      "allowSSH": {
        "type": "boolean"
      },
      "allowMetadataWrite": {
        "type": "boolean"
      },
      "expectedRevision": {
        "type": "integer",
        "minimum": 0
      }
    },
    "required": [
      "allowSSH",
      "allowMetadataWrite",
      "expectedRevision"
    ]
  },
  "FleetV2LocalAlarmRulesGetRequest": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "streamId": {
        "type": "string",
        "pattern": "^[1-9][0-9]{0,18}$"
      },
      "sourceId": {
        "type": "string",
        "pattern": "^[1-9][0-9]{0,18}$"
      },
      "points": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "collectionId": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "activeVersion": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "sampleStatus": {
            "type": "string",
            "enum": [
              "all",
              "abnormal",
              "missing",
              "notGood"
            ]
          },
          "hasRules": {
            "type": "boolean"
          },
          "locateCollectionId": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "page": {
            "type": "integer",
            "minimum": 1,
            "maximum": 1000000
          },
          "size": {
            "type": "integer",
            "minimum": 1,
            "maximum": 100
          },
          "search": {
            "type": "string",
            "maxLength": 256
          },
          "locate": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          }
        },
        "required": [
          "page",
          "size"
        ]
      }
    },
    "required": [],
    "oneOf": [
      {
        "required": [
          "streamId"
        ]
      },
      {
        "required": [
          "sourceId"
        ]
      }
    ]
  },
  "FleetV2LocalAlarmRuleRequest": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "streamId": {
        "type": "string",
        "pattern": "^[1-9][0-9]{0,18}$"
      },
      "sourceId": {
        "type": "string",
        "pattern": "^[1-9][0-9]{0,18}$"
      },
      "expectedRevision": {
        "type": "integer",
        "minimum": 0
      },
      "rule": {
        "allOf": [
          {
            "$ref": "#/components/schemas/FleetV2AppliedAlarmRule"
          }
        ]
      }
    },
    "required": [
      "expectedRevision",
      "rule"
    ],
    "oneOf": [
      {
        "required": [
          "streamId"
        ]
      },
      {
        "required": [
          "sourceId"
        ]
      }
    ]
  },
  "FleetV2LocalAlarmListRequest": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "page": {
        "type": "integer",
        "minimum": 1
      },
      "size": {
        "type": "integer",
        "minimum": 1,
        "maximum": 100
      },
      "kind": {
        "type": "string",
        "enum": [
          "missing",
          "quality",
          "threshold",
          "state",
          "rate",
          "stale",
          "flat",
          "frequency",
          "sourceWatch",
          "streamExecution",
          "streamWrite"
        ]
      },
      "severity": {
        "type": "string",
        "enum": [
          "warning",
          "critical"
        ]
      },
      "state": {
        "type": "string",
        "enum": [
          "open",
          "resolved"
        ]
      },
      "acknowledged": {
        "type": "boolean"
      },
      "search": {
        "type": "string"
      },
      "instanceId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "sourceId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "streamId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "collectionId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "recordId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "field": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "from": {
        "type": "integer",
        "minimum": 0
      },
      "to": {
        "type": "integer",
        "minimum": 0
      }
    },
    "required": [
      "streamId"
    ]
  },
  "FleetV2LocalAlarmAckRequest": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "streamId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "instanceId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      }
    },
    "required": [
      "streamId",
      "instanceId"
    ]
  },
  "FleetV2StorageRequest": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "nodeId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "targetCollectionId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      }
    },
    "required": []
  },
  "FleetV2CollectionSyncRequest": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "nodeId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "page": {
        "type": "integer",
        "minimum": 1
      }
    },
    "required": [
      "nodeId"
    ]
  },
  "FleetV2ControlGrant": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "allowAutomatic": {
        "type": "boolean",
        "default": false
      },
      "centerId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "controlCode": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "expectedRevision": {
        "type": "integer",
        "minimum": 0
      },
      "capabilityVersion": {
        "type": "string",
        "minLength": 64,
        "maxLength": 64
      },
      "inputSchema": {
        "type": "object"
      },
      "maxTtlMs": {
        "type": "integer",
        "minimum": 1000,
        "maximum": 300000
      },
      "minIntervalMs": {
        "type": "integer",
        "minimum": 1000,
        "maximum": 86400000
      },
      "enabled": {
        "type": "boolean"
      }
    },
    "required": [
      "centerId",
      "controlCode"
    ]
  },
  "FleetV2Configure": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "centerUrl": {
        "type": "string"
      },
      "nodeId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "enrollmentCode": {
        "type": "string"
      },
      "networkNodeId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      }
    },
    "required": [
      "centerUrl",
      "nodeId",
      "enrollmentCode"
    ]
  },
  "FleetV2TransportRequest": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "resourceId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "payload": {
        "type": "object",
        "description": "Operation-specific body; business data is delivered through Collection storage."
      }
    },
    "required": [
      "resourceId",
      "payload"
    ]
  },
  "FleetV2CollectionScopeResult": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "mode": {
        "type": "string",
        "enum": [
          "all",
          "selected"
        ]
      },
      "collectionIds": {
        "type": "array",
        "items": {
          "type": "string",
          "minLength": 1,
          "maxLength": 128
        },
        "maxItems": 2000,
        "uniqueItems": true
      },
      "revision": {
        "type": "integer",
        "minimum": 0
      }
    },
    "required": [
      "mode",
      "collectionIds",
      "revision"
    ]
  },
  "FleetV2AccessResult": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "allowControl": {
        "type": "boolean",
        "description": "Edge-owned remote Control admission switch; defaults to false. Per-Control published capability and grants remain required."
      },
      "allowSSH": {
        "type": "boolean"
      },
      "allowMetadataWrite": {
        "type": "boolean"
      },
      "revision": {
        "type": "integer",
        "minimum": 0
      }
    },
    "required": [
      "allowSSH",
      "allowMetadataWrite",
      "allowControl",
      "revision"
    ]
  },
  "FleetV2CurrentResult": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "enabled": {
        "type": "boolean"
      },
      "registrationStatus": {
        "type": "string"
      },
      "installationId": {
        "type": "string"
      },
      "keyId": {
        "type": "string"
      },
      "publicKey": {
        "type": "string"
      },
      "endpoint": {
        "type": "string"
      },
      "businessStatus": {
        "type": "string",
        "enum": [
          "available",
          "unavailable"
        ],
        "description": "Result of a fresh authenticated center probe, independent of persisted registration."
      },
      "checkedAt": {
        "type": "integer"
      },
      "connection": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "centerType": {
            "type": "string",
            "enum": [
              "enterprise",
              "cloud"
            ]
          },
          "networkMode": {
            "type": "string",
            "enum": [
              "direct",
              "tailscale"
            ]
          },
          "businessEndpoint": {
            "type": "string"
          },
          "centerTlsFingerprint": {
            "type": "string"
          },
          "centerId": {
            "type": "string"
          },
          "centerPublicKey": {
            "type": "string"
          },
          "centerUrl": {
            "type": "string"
          },
          "nodeId": {
            "type": "string"
          },
          "keyId": {
            "type": "string"
          },
          "registeredAt": {
            "type": "integer"
          }
        },
        "required": []
      },
      "switch": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "state": {
            "type": "string",
            "enum": [
              "network",
              "registration",
              "verification",
              "ready",
              "cancelled"
            ]
          },
          "centerUrl": {
            "type": "string"
          },
          "nodeId": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "errorCode": {
            "type": "string"
          },
          "updatedAt": {
            "type": "integer"
          }
        },
        "required": [
          "state",
          "centerUrl",
          "nodeId",
          "updatedAt"
        ]
      },
      "network": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "mode": {
            "type": "string",
            "enum": [
              "direct",
              "tailscale"
            ]
          },
          "state": {
            "type": "string",
            "enum": [
              "direct",
              "unavailable",
              "unjoined",
              "online",
              "offline",
              "initializing"
            ]
          },
          "nodeId": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "loginServer": {
            "type": "string"
          },
          "addresses": {
            "type": "array",
            "items": {
              "type": "string"
            }
          },
          "errorCode": {
            "type": "string"
          },
          "checkedAt": {
            "type": "integer"
          }
        },
        "required": [
          "state"
        ]
      },
      "tokenConfigured": {
        "type": "boolean",
        "description": "The local Agent retains a configured token. The secret is never returned."
      },
      "requestedConnection": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "centerUrl": {
            "type": "string"
          },
          "nodeId": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "state": {
            "type": "string"
          }
        },
        "required": [
          "centerUrl",
          "nodeId",
          "state"
        ]
      },
      "connectionReason": {
        "type": "string",
        "enum": [
          "BUSINESS_REGISTRATION_PENDING"
        ],
        "description": "The requested token target does not match the existing business registration. Do not show the previous center as connected to the new target."
      },
      "access": {
        "$ref": "#/components/schemas/FleetV2AccessResult"
      },
      "collectionScope": {
        "$ref": "#/components/schemas/FleetV2CollectionScopeResult"
      },
      "managementRetry": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "lastAttemptAt": {
            "type": "integer"
          },
          "nextAttemptAt": {
            "type": "integer"
          }
        },
        "required": [
          "lastAttemptAt"
        ]
      }
    },
    "required": [
      "enabled",
      "registrationStatus"
    ]
  },
  "FleetV2SyncedUsersResult": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "list": {
        "type": "array",
        "items": {
          "type": "object",
          "additionalProperties": false,
          "properties": {
            "userId": {
              "type": "integer"
            },
            "userName": {
              "type": "string"
            },
            "nickName": {
              "type": "string"
            },
            "email": {
              "type": "string"
            },
            "phone": {
              "type": "string"
            },
            "status": {
              "type": "integer"
            },
            "isRandomPwd": {
              "type": "boolean"
            },
            "deletedTime": {
              "type": "integer"
            },
            "roleList": {
              "type": "array",
              "items": {
                "type": "object",
                "additionalProperties": false,
                "properties": {
                  "roleId": {
                    "type": "integer"
                  },
                  "roleName": {
                    "type": "string"
                  },
                  "roleCode": {
                    "type": "string"
                  }
                },
                "required": []
              }
            }
          },
          "required": []
        }
      },
      "total": {
        "type": "integer"
      }
    },
    "required": [
      "list",
      "total"
    ]
  },
  "FleetV2CollectionStorageResult": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "policy": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "mode": {
            "type": "string",
            "enum": [
              "local",
              "both"
            ]
          },
          "revision": {
            "type": "integer",
            "minimum": 0
          },
          "centerId": {
            "type": "string"
          },
          "updatedAt": {
            "type": "integer"
          }
        },
        "required": [
          "mode",
          "revision",
          "centerId",
          "updatedAt"
        ]
      },
      "effectiveRevision": {
        "type": "integer"
      },
      "state": {
        "type": "string",
        "enum": [
          "effective"
        ]
      },
      "connected": {
        "type": "boolean",
        "description": "A pinned center connection is configured; this does not assert current network availability."
      },
      "definitions": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "total": {
            "type": "integer"
          },
          "synced": {
            "type": "integer"
          },
          "pending": {
            "type": "integer"
          },
          "failed": {
            "type": "integer"
          }
        },
        "required": [
          "total",
          "synced",
          "pending",
          "failed"
        ]
      },
      "deliveryCenterId": {
        "type": "string",
        "description": "Identity of the currently saved center binding; empty when none is valid. Delivery counters refer only to this center, not a pending registration candidate."
      },
      "historicalDelivery": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "pending": {
            "type": "integer",
            "description": "Retained undelivered events for other or no-longer-bound centers, including unknown legacy destinations."
          },
          "failed": {
            "type": "integer",
            "description": "Historical failed deliveries, including retained rejections, blocked dependents and missing recovery copies."
          },
          "centers": {
            "type": "integer",
            "description": "Historical destinations with outstanding or failed deliveries, including unknown destinations."
          }
        },
        "required": [
          "pending",
          "failed",
          "centers"
        ]
      },
      "delivery": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "received": {
            "type": "integer",
            "description": "Accepted events for the saved center binding only, including retained completed events."
          },
          "pending": {
            "type": "integer",
            "description": "Durable events not yet acknowledged as committed by the center."
          },
          "committed": {
            "type": "integer",
            "description": "Events acknowledged after the center transaction committed."
          },
          "failed": {
            "type": "integer",
            "description": "Failed deliveries, including retryable errors, rejected items, blocked dependents and missing recovery copies."
          },
          "rejected": {
            "type": "integer",
            "description": "Events rejected by the center with a definite data error."
          },
          "blocked": {
            "type": "integer",
            "description": "Events held behind a rejected Record."
          },
          "backfillPending": {
            "type": "integer",
            "description": "Locally committed Samples awaiting outbox admission."
          },
          "backfillMissing": {
            "type": "integer",
            "description": "Overflow Samples whose original local generation is missing."
          },
          "backfillOversized": {
            "type": "integer",
            "description": "Locally retained Samples whose stored representation exceeds the replay limits."
          }
        },
        "required": [
          "received",
          "pending",
          "committed",
          "failed"
        ]
      }
    },
    "required": [
      "policy",
      "effectiveRevision",
      "state",
      "connected",
      "definitions",
      "deliveryCenterId",
      "delivery",
      "historicalDelivery"
    ]
  },
  "FleetV2AlarmRulesResult": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "pointPage": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "list": {
            "type": "array",
            "items": {
              "type": "object",
              "additionalProperties": false,
              "properties": {
                "id": {
                  "type": "string",
                  "minLength": 1,
                  "maxLength": 128
                },
                "collectionId": {
                  "type": "string",
                  "minLength": 1,
                  "maxLength": 128
                },
                "data": {
                  "type": "object",
                  "additionalProperties": true
                },
                "latestSample": {
                  "type": "object",
                  "additionalProperties": false,
                  "properties": {
                    "data": {
                      "type": "object",
                      "additionalProperties": true
                    },
                    "quality": {
                      "type": "string"
                    },
                    "time": {
                      "type": "integer"
                    }
                  },
                  "required": [
                    "data",
                    "quality",
                    "time"
                  ]
                }
              },
              "required": [
                "id",
                "collectionId",
                "data"
              ]
            }
          },
          "summary": {
            "type": "object",
            "additionalProperties": false,
            "properties": {
              "activeVersion": {
                "type": "string",
                "minLength": 1,
                "maxLength": 128
              },
              "reported": {
                "type": "integer",
                "minimum": 0
              },
              "abnormal": {
                "type": "integer",
                "minimum": 0
              },
              "missing": {
                "type": "integer",
                "minimum": 0
              },
              "notGood": {
                "type": "integer",
                "minimum": 0
              }
            },
            "required": [
              "activeVersion",
              "reported",
              "abnormal",
              "missing"
            ]
          },
          "total": {
            "type": "integer",
            "minimum": 0
          },
          "page": {
            "type": "integer"
          },
          "size": {
            "type": "integer"
          }
        },
        "required": [
          "list",
          "total",
          "page",
          "size"
        ]
      },
      "items": {
        "type": "array",
        "items": {
          "$ref": "#/components/schemas/FleetV2AppliedAlarmRule"
        }
      },
      "droppedObservations": {
        "type": "integer",
        "minimum": 0
      },
      "staleRuleIds": {
        "type": "array",
        "items": {
          "type": "string",
          "minLength": 1,
          "maxLength": 128
        }
      }
    },
    "required": [
      "items",
      "droppedObservations",
      "staleRuleIds"
    ]
  },
  "FleetV2AppliedAlarmRule": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "id": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "revision": {
        "type": "integer",
        "minimum": 0
      },
      "kind": {
        "type": "string",
        "enum": [
          "missing",
          "quality",
          "threshold",
          "state",
          "rate",
          "stale",
          "flat",
          "frequency",
          "sourceWatch",
          "streamExecution",
          "streamWrite"
        ]
      },
      "enabled": {
        "type": "boolean"
      },
      "severity": {
        "type": "string",
        "enum": [
          "warning",
          "critical"
        ]
      },
      "binding": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "sourceId": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "streamId": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "versionId": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "entryId": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "collectionId": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "recordId": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "field": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "resourceRef": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          },
          "unit": {
            "type": "string",
            "maxLength": 64
          },
          "generation": {
            "type": "string",
            "minLength": 1,
            "maxLength": 128
          }
        },
        "required": []
      },
      "recipients": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "mode": {
            "type": "string",
            "enum": [
              "inherit",
              "custom"
            ]
          },
          "userIds": {
            "type": "array",
            "items": {
              "type": "string",
              "pattern": "^[1-9][0-9]{0,18}$"
            },
            "maxItems": 100
          },
          "groupIds": {
            "type": "array",
            "items": {
              "type": "string",
              "pattern": "^[1-9][0-9]{0,18}$"
            },
            "maxItems": 100
          },
          "connectorIds": {
            "type": "array",
            "maxItems": 100,
            "items": {
              "type": "string",
              "format": "uuid"
            },
            "description": "Enabled notification connectors at the editing site."
          },
          "titleTemplate": {
            "type": "string",
            "maxLength": 200,
            "description": "Optional single-line title for the selected connectors. Empty uses the original alarm title."
          },
          "messageTemplate": {
            "type": "string",
            "maxLength": 4096,
            "description": "Optional body for the selected connectors. Empty uses the original alarm text. Does not affect inbox notifications."
          }
        },
        "required": [
          "mode"
        ],
        "description": "Stream point rules only. Omit to preserve the current selection. Inherit uses platform targets and templates. Custom requires 1–100 users, groups and connectors in total, from the editing site."
      },
      "high": {
        "type": "number"
      },
      "low": {
        "type": "number"
      },
      "stateValue": {
        "oneOf": [
          {
            "type": "boolean"
          },
          {
            "type": "integer",
            "minimum": -9007199254740991,
            "maximum": 9007199254740991
          },
          {
            "type": "string",
            "maxLength": 128
          }
        ],
        "description": "Exact match for a boolean, integer or string Sample field."
      },
      "rateLimit": {
        "type": "number",
        "minimum": 0,
        "exclusiveMinimum": true,
        "description": "Maximum absolute change per second in the Sample field unit."
      },
      "frequencyTolerancePercent": {
        "type": "number",
        "minimum": 0,
        "maximum": 100,
        "description": "Permitted percentage deviation from the deployed acquisition interval, used by frequency rules."
      },
      "delayMs": {
        "type": "integer",
        "minimum": 0,
        "maximum": 86400000,
        "description": "For stale rules, maximum Sample age. For flat rules, minimum unchanged duration."
      },
      "recoveryMs": {
        "type": "integer",
        "minimum": 0,
        "maximum": 86400000
      },
      "expectedIntervalMs": {
        "type": "integer",
        "minimum": 0,
        "maximum": 86400000,
        "description": "For flat and frequency rules, derived on Edge from the active timer or explicitly configured OPC UA polling interval."
      },
      "graceMs": {
        "type": "integer",
        "minimum": 0,
        "maximum": 86400000
      },
      "hysteresis": {
        "type": "number",
        "minimum": 0
      },
      "failCount": {
        "type": "integer",
        "minimum": 0
      }
    },
    "required": [
      "kind",
      "enabled",
      "severity",
      "binding"
    ]
  },
  "FleetV2Reconnect": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "centerId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "nodeId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128
      },
      "registeredAt": {
        "type": "integer",
        "minimum": 1
      }
    },
    "required": [
      "centerId",
      "nodeId",
      "registeredAt"
    ]
  },
  "FleetV2ReconnectResult": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "state": {
        "type": "string",
        "enum": [
          "requested",
          "inProgress"
        ]
      }
    },
    "required": [
      "state"
    ]
  }
};

export function fleetInternalContract() {
 const paths={};
 const results={
  "connectionReconnect": "FleetV2ReconnectResult",
  "connectionCollectionsSave": "FleetV2CollectionScopeResult",
  "connectionAccessGet": "FleetV2AccessResult",
  "connectionAccessSave": "FleetV2AccessResult",
  "alarmsLocalRulesGet": "FleetV2AlarmRulesResult",
  "alarmsLocalRulesPut": "FleetV2AppliedAlarmRule",
  "localStorageGet": "FleetV2CollectionStorageResult",
  "currentGet": "FleetV2CurrentResult",
  "connectionUsers": "FleetV2SyncedUsersResult"
};
 for(const op of fleetOperations) paths[op.suffix]={post:{
  operationId:op.handler,tags:['Fleet'],summary:op.summary,
  requestBody:{required:true,content:{'application/json':{schema:{$ref:'#/components/schemas/'+op.request}}}},
  responses:{'200':{description:'Operation result',content:{'application/json':{schema:results[op.name]?{allOf:[{$ref:'#/components/schemas/FleetV2Envelope'},{type:'object',properties:{data:{$ref:'#/components/schemas/'+results[op.name]}}}]}:{$ref:'#/components/schemas/FleetV2Envelope'}}}}}
 }};
 for (const [handler,path,schema] of fleetPeerOperations) {
  paths['/fleet/execution'+path]={post:{
   operationId:handler,tags:['Fleet'],summary:'Target-side Fleet '+path,
   security:[{FleetTask:[]}],
   description:'Requires a scoped node/task token; no user administrator fallback.',
   requestBody:{required:true,content:{'application/json':{schema:{$ref:'#/components/schemas/'+schema}}}},
   responses:{'200':{description:'Operation result',content:{'application/json':{schema:{$ref:'#/components/schemas/FleetV2Envelope'}}}}}
  }};
 }

 const required=new Set(['FleetV2Envelope',...fleetOperations.map(op=>op.request),...fleetNodeOperations.flatMap(([, ,schema])=>[schema,schema+'Result']),...fleetPeerOperations.map(([, ,schema])=>schema),...Object.entries(results).filter(([op])=>fleetOperations.some(item=>item.name===op)).map(([,schema])=>schema)]);
 for(const name of required) for(const match of JSON.stringify(fleetSchemas[name]).matchAll(/#\/components\/schemas\/(\w+)/g)) required.add(match[1]);
 const internalSchemas=Object.fromEntries([...required].map(name=>[name,fleetSchemas[name]]));
 return {paths,schemas:internalSchemas,securitySchemes:{FleetTask:{type:'http',scheme:'bearer',bearerFormat:'EdDSA JWT',description:'Short-lived node/task identity, bound to target, exact operation and resource.'}},tags:[{name:'Fleet',description:'Local Edge connection settings and authenticated peer operations.'}]};
}
