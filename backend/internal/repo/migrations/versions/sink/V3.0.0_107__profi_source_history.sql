-- Keep the redacted Source revision verifiable for PROFINET IO and PROFIBUS DP connections.
CREATE OR REPLACE FUNCTION public.uns_source_history_protocol(value text) RETURNS text
LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
 SELECT CASE WHEN value IN ('http','http-api','http_push','oauth2','mqtt_device','mqtt','sql','modbus',
 'modbus-tcp','modbus-rtu','opcua','bacnet-ip','sap','teamcenter','edge','usb-hid','file-read','edge-sql',
 'open-protocol','s7','ethernet-ip','ethercat','io-link','keyence-iv2','profinet-io','profibus-dp','mc-slmp','fins','ads','iec104','knxnet-ip','snmp','dlt645') THEN value ELSE 'unknown' END
$$;
