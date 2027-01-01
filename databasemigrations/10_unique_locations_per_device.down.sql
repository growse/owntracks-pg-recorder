-- Fails if locations from different devices have come in the same second since the up migration,
-- which is what it allowed.
ALTER TABLE public.locations
    ADD CONSTRAINT locations_unique_point_devicetimestamp UNIQUE (point, devicetimestamp);

ALTER TABLE public.locations
    ADD CONSTRAINT unique_device_timestamps UNIQUE (devicetimestamp);

DROP INDEX public.idx_locations_devicetimestamp;

ALTER TABLE public.locations
    DROP CONSTRAINT locations_unique_user_device_devicetimestamp;
