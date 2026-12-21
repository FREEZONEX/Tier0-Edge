// Schema and operations aligned with Cloud dev 50e808e98; Enterprise authentication and permission generation remain local.
const definitions = {
  "CloudAutoIndexField": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "field": {
        "type": "string",
        "minLength": 1,
        "maxLength": 512,
        "description": "业务字段路径，与 indexes 声明写法相同，不带 data. 前缀。"
      },
      "direction": {
        "type": "string",
        "enum": [
          "asc",
          "desc"
        ]
      },
      "form": {
        "type": "string",
        "enum": [
          "json",
          "scalar"
        ],
        "description": "json：过滤列（等值、$in、范围），按 JSON 原值比较；scalar：排序列，按标量比较（数字、布尔按类型）。"
      }
    },
    "required": [
      "field",
      "direction",
      "form"
    ],
    "description": "自动索引的一列。"
  },
  "CloudAutoIndexSpec": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "paths": {
        "type": "array",
        "items": {
          "type": "string",
          "minLength": 1,
          "maxLength": 512
        },
        "minItems": 1,
        "maxItems": 3,
        "description": "各列字段路径，顺序与 fields 一致。"
      },
      "fields": {
        "type": "array",
        "items": {
          "$ref": "#/components/schemas/CloudAutoIndexField"
        },
        "minItems": 1,
        "maxItems": 3
      }
    },
    "required": [
      "paths",
      "fields"
    ],
    "description": "自动索引规格：最多 3 列，等值列在前，然后排序列，最后一个范围列。"
  },
  "CloudAutoIndexReason": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "shapeHash": {
        "type": "string",
        "description": "查询形状哈希，与 slowShapes[].shapeHash 对应。"
      },
      "calls": {
        "type": "integer",
        "minimum": 0,
        "description": "建索引前统计窗口内的调用次数。"
      },
      "p95BeforeMs": {
        "type": "number",
        "minimum": 0,
        "description": "建索引前的 p95 耗时（毫秒）。"
      },
      "timeouts": {
        "type": "integer",
        "minimum": 0,
        "description": "建索引前统计窗口内的 QUERY_TIMEOUT 次数。"
      }
    },
    "required": [
      "shapeHash",
      "calls",
      "p95BeforeMs",
      "timeouts"
    ],
    "description": "为哪类查询建的索引；只有查询形状和统计，不含查询值。"
  },
  "CloudAutoIndex": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "id": {
        "type": "string",
        "pattern": "^(auto|query)-index-[0-9a-f]{32}$",
        "description": "自动索引的任务 ID（autoIndexes[].id）。"
      },
      "name": {
        "type": "string",
        "description": "主物理索引名；新建的为 qa_ 前缀，接管的存量索引保留原名。"
      },
      "physicalNames": {
        "type": "array",
        "items": {
          "type": "string"
        },
        "minItems": 1,
        "maxItems": 2,
        "description": "全部物理索引名；接管的存量普通索引可能是 _j、_v 一对，新建的只有一个。"
      },
      "spec": {
        "$ref": "#/components/schemas/CloudAutoIndexSpec"
      },
      "state": {
        "type": "string",
        "enum": [
          "pending",
          "building",
          "ready",
          "replacing",
          "removing",
          "failed"
        ],
        "description": "replacing 表示正在被更优的索引替换，替换完成前仍然可用。"
      },
      "error": {
        "type": "string",
        "description": "state=failed 时的错误码。"
      },
      "origin": {
        "type": "string",
        "enum": [
          "auto"
        ]
      },
      "takenOver": {
        "type": "integer",
        "enum": [
          0,
          1
        ],
        "description": "1 表示由存量普通声明索引接管而来，0 表示平台新建。"
      },
      "pinned": {
        "type": "integer",
        "enum": [
          0,
          1
        ],
        "description": "1 表示已固定：平台不删除、不重建；0 表示未固定。"
      },
      "reason": {
        "allOf": [
          {
            "$ref": "#/components/schemas/CloudAutoIndexReason"
          }
        ],
        "nullable": true,
        "description": "新建原因；接管的存量索引为 null。"
      },
      "p95AfterMs": {
        "type": "number",
        "minimum": 0,
        "nullable": true,
        "description": "就绪 24 小时后同一查询的 p95 耗时（毫秒）；尚未复核为 null。"
      },
      "replaces": {
        "type": "array",
        "items": {
          "type": "string"
        },
        "description": "本索引替换掉的旧索引 ID。"
      },
      "createdAt": {
        "type": "integer",
        "description": "任务创建时间，Unix 毫秒。"
      },
      "lastUsedAt": {
        "type": "integer",
        "nullable": true,
        "description": "最近一次观察到被查询使用的时间（按天快照，Unix 毫秒）；没有记录为 null。"
      }
    },
    "required": [
      "id",
      "name",
      "physicalNames",
      "spec",
      "state",
      "origin",
      "takenOver",
      "pinned",
      "reason",
      "p95AfterMs",
      "replaces",
      "createdAt",
      "lastUsedAt"
    ],
    "description": "平台为 Record 查询自动维护的索引。"
  },
  "CloudSlowQuerySortField": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "field": {
        "type": "string",
        "minLength": 1,
        "maxLength": 512
      },
      "direction": {
        "type": "string",
        "enum": [
          "asc",
          "desc"
        ]
      }
    },
    "required": [
      "field",
      "direction"
    ]
  },
  "CloudSlowQueryAdvice": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "code": {
        "type": "string",
        "description": "处理结论：indexed 已有索引覆盖；building 正在建索引（见 indexId）；observing 未达到建索引条件，继续观察；notIndexable 条件无法用索引加速，需改查询写法；collectionTooSmall 集合太小；writeHeavy 写多读少；quotaFull 索引配额已满；disabled 规格已禁用；cooldown 7 天内删过该规格；adviseOnly 当前只给建议不执行；deferred 体积或磁盘水位超限，只给建议。可能增加新值，未知值按 observing 处理。"
      },
      "indexId": {
        "type": "string",
        "description": "相关的自动索引 ID；没有时省略。"
      }
    },
    "required": [
      "code"
    ],
    "description": "平台对该查询形状的处理结论。"
  },
  "CloudSlowQueryShape": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "shapeHash": {
        "type": "string",
        "description": "查询形状哈希。"
      },
      "op": {
        "type": "string",
        "enum": [
          "find",
          "count",
          "aggregate",
          "lookup",
          "updateMany",
          "deleteMany"
        ],
        "description": "查询类型；findPage 与 queryBatch 计入 find 或 count，$lookup 关联查询记为 lookup。"
      },
      "eq": {
        "type": "array",
        "items": {
          "type": "string",
          "minLength": 1,
          "maxLength": 512
        },
        "description": "等值条件字段。"
      },
      "in": {
        "type": "array",
        "items": {
          "type": "string",
          "minLength": 1,
          "maxLength": 512
        },
        "description": "$in 条件字段。"
      },
      "range": {
        "type": "array",
        "items": {
          "type": "string",
          "minLength": 1,
          "maxLength": 512
        },
        "description": "范围条件字段（$gt、$gte、$lt、$lte）。"
      },
      "sort": {
        "type": "array",
        "items": {
          "$ref": "#/components/schemas/CloudSlowQuerySortField"
        },
        "description": "排序字段与方向。"
      },
      "noIndexable": {
        "type": "array",
        "items": {
          "type": "string"
        },
        "description": "无法用索引加速的条件运算符，例如 $regex、$ne、$or。"
      },
      "calls": {
        "type": "integer",
        "minimum": 0,
        "description": "最近 24 小时调用次数。"
      },
      "p95Ms": {
        "type": "number",
        "minimum": 0,
        "description": "最近 24 小时 p95 耗时（毫秒，按直方图估算）。"
      },
      "timeouts": {
        "type": "integer",
        "minimum": 0,
        "description": "最近 24 小时 QUERY_TIMEOUT 次数。"
      },
      "advice": {
        "$ref": "#/components/schemas/CloudSlowQueryAdvice"
      }
    },
    "required": [
      "shapeHash",
      "op",
      "eq",
      "in",
      "range",
      "sort",
      "noIndexable",
      "calls",
      "p95Ms",
      "timeouts",
      "advice"
    ],
    "description": "慢查询形状：只有字段路径和统计，不含查询值。"
  },
  "CloudAutoIndexDisabledSpec": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "specKey": {
        "type": "string",
        "description": "规格键（列、方向、写法），启用时使用同一 fields。"
      },
      "spec": {
        "$ref": "#/components/schemas/CloudAutoIndexSpec"
      },
      "disabledAt": {
        "type": "integer",
        "description": "禁用时间，Unix 毫秒。"
      }
    },
    "required": [
      "specKey",
      "spec",
      "disabledAt"
    ],
    "description": "已禁用、平台不再自动建的索引规格。"
  },
  "CloudAutoIndexPinReq": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "collectionId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128,
        "description": "集合 ID。"
      },
      "indexId": {
        "type": "string",
        "pattern": "^(auto|query)-index-[0-9a-f]{32}$",
        "description": "自动索引的任务 ID（autoIndexes[].id）。"
      },
      "action": {
        "type": "string",
        "enum": [
          "pin",
          "unpin"
        ],
        "description": "pin 固定：平台不删除、不重建；unpin 取消固定。"
      }
    },
    "required": [
      "collectionId",
      "indexId",
      "action"
    ]
  },
  "CloudAutoIndexPinResponse": {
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
      "data": {
        "$ref": "#/components/schemas/CloudAutoIndex"
      }
    },
    "required": [
      "code",
      "msg",
      "requestId",
      "data"
    ]
  },
  "CloudAutoIndexDisableReq": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "collectionId": {
        "type": "string",
        "minLength": 1,
        "maxLength": 128,
        "description": "集合 ID。"
      },
      "fields": {
        "type": "array",
        "items": {
          "$ref": "#/components/schemas/CloudAutoIndexField"
        },
        "minItems": 1,
        "maxItems": 3,
        "description": "要禁用或启用的规格，取自 autoIndexes[].spec.fields 或 disabledAutoIndexSpecs[].spec.fields。"
      },
      "action": {
        "type": "string",
        "enum": [
          "disable",
          "enable"
        ],
        "description": "disable 禁用：已有的同规格自动索引被删除，以后不再自动建；enable 恢复自动管理。"
      }
    },
    "required": [
      "collectionId",
      "fields",
      "action"
    ]
  },
  "CloudAutoIndexDisableResponse": {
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
      "data": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "collectionId": {
            "type": "string"
          },
          "specKey": {
            "type": "string"
          },
          "spec": {
            "$ref": "#/components/schemas/CloudAutoIndexSpec"
          },
          "state": {
            "type": "string",
            "enum": [
              "disabled",
              "enabled"
            ]
          },
          "removingIndexIds": {
            "type": "array",
            "items": {
              "type": "string"
            },
            "description": "因禁用而开始删除的自动索引 ID。"
          }
        },
        "required": [
          "collectionId",
          "specKey",
          "spec",
          "state",
          "removingIndexIds"
        ]
      }
    },
    "required": [
      "code",
      "msg",
      "requestId",
      "data"
    ]
  }
};
export function autoIndexContract(schemas) { Object.assign(schemas, structuredClone(definitions)); return [
  {
    "name": "autoIndexPin",
    "handler": "UnsV2AutoIndexPin",
    "suffix": "/uns/auto-indexes/pin",
    "request": "CloudAutoIndexPinReq",
    "response": "CloudAutoIndexPinResponse",
    "resource": "autoIndex",
    "resourceId": 214,
    "permission": "uns.write",
    "minPermission": 3,
    "summary": "固定或取消固定自动索引",
    "example": {
      "collectionId": "orders",
      "indexId": "auto-index-0123456789abcdef0123456789abcdef",
      "action": "pin"
    },
    "mutation": "runtime",
    "runtime": true,
    "appAllowed": false,
    "mcp": false
  },
  {
    "name": "autoIndexDisable",
    "handler": "UnsV2AutoIndexDisable",
    "suffix": "/uns/auto-indexes/disable",
    "request": "CloudAutoIndexDisableReq",
    "response": "CloudAutoIndexDisableResponse",
    "resource": "autoIndex",
    "resourceId": 214,
    "permission": "uns.write",
    "minPermission": 3,
    "summary": "禁用或启用自动索引规格",
    "example": {
      "collectionId": "orders",
      "fields": [
        {
          "field": "status",
          "direction": "asc",
          "form": "json"
        },
        {
          "field": "createdAt",
          "direction": "desc",
          "form": "scalar"
        }
      ],
      "action": "disable"
    },
    "mutation": "runtime",
    "runtime": true,
    "appAllowed": false,
    "mcp": false
  }
]; }
