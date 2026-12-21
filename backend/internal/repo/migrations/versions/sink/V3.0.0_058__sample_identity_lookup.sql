CREATE OR REPLACE FUNCTION public.check_sample_logical_identity() RETURNS trigger
LANGUAGE plpgsql AS $function$
BEGIN
    IF TG_OP='UPDATE' AND (NEW.collection_id,NEW.record_id,NEW.id,NEW.time)
        IS NOT DISTINCT FROM (OLD.collection_id,OLD.record_id,OLD.id,OLD.time) THEN
        RETURN NEW;
    END IF;
    -- A repeatable-read snapshot can predate the record identity lock.
    IF current_setting('transaction_isolation')='repeatable read' THEN
        RAISE EXCEPTION 'Sample identity writes require READ COMMITTED or SERIALIZABLE isolation'
            USING ERRCODE='0A000';
    END IF;
    -- The closed ID range is a point lookup but retains ID in the sort key.
    -- Ordering by ID before time favors the primary key on new chunks that
    -- lack statistics. The history index puts time first and can scan every
    -- Sample of the Record to prove that a new ID is absent.
    PERFORM 1 FROM public.uns_sample s
    WHERE s.collection_id=NEW.collection_id AND s.record_id=NEW.record_id
      AND s.id>=NEW.id AND s.id<=NEW.id AND s.time<>NEW.time
      AND (TG_OP='INSERT' OR (s.collection_id,s.record_id,s.id,s.time)
           IS DISTINCT FROM (OLD.collection_id,OLD.record_id,OLD.id,OLD.time))
    ORDER BY s.id,s.time
    LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'Sample identity already exists at a different time'
            USING ERRCODE='23505', CONSTRAINT='uns_sample_logical_identity';
    END IF;
    RETURN NEW;
END
$function$;
