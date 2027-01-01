-- A location is a duplicate only when the same device sends it again. Until now any two locations
-- in the same second were, from whichever users and devices, and so were two people's in the same
-- place in the same second: the second of each was dropped. Locations from before "user" and
-- device were recorded have neither, and NULLs never clash.
ALTER TABLE public.locations
    ADD CONSTRAINT locations_unique_user_device_devicetimestamp UNIQUE ("user", device, devicetimestamp);

-- unique_device_timestamps was the only index on devicetimestamp, which most queries filter or sort
-- on.
CREATE INDEX idx_locations_devicetimestamp ON public.locations USING btree (devicetimestamp);

ALTER TABLE public.locations
    DROP CONSTRAINT IF EXISTS unique_device_timestamps;

ALTER TABLE public.locations
    DROP CONSTRAINT IF EXISTS locations_unique_point_devicetimestamp;
