-- Tours: a window of a device's locations, shared by an unguessable URL.
create table public.tours
(
    uuid        uuid primary key     default gen_random_uuid(),
    "user"      text        not null,
    device      text        not null,
    label       text        not null default '',
    from_time   timestamptz not null,
    to_time     timestamptz not null,
    created_at  timestamptz not null default now()
);

create index tours_user_device_idx on public.tours ("user", device);
