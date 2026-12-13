-- Inverter history. Applied on every start; all statements are idempotent.

CREATE TABLE IF NOT EXISTS history (
    resolution text             NOT NULL CHECK (resolution IN ('minutes', 'day', 'month', 'year')),
    quantity   text             NOT NULL,
    ts         timestamptz      NOT NULL, -- as stamped by the inverter (UTC); daily and longer entries end 23:59:59
    value      double precision NOT NULL,
    PRIMARY KEY (resolution, quantity, ts)
);

-- Energy views: Wh per UTC day / month / year. The inverter's day is the UTC day.
-- grid_feed_wh is positive here; the inverter reports feed-in as a negative number.
CREATE OR REPLACE VIEW energy_daily AS
SELECT (ts AT TIME ZONE 'UTC')::date                     AS day,
       max(value) FILTER (WHERE quantity = 'eload')      AS load_wh,
       max(value) FILTER (WHERE quantity = 'egrid_load') AS grid_load_wh,
       -min(value) FILTER (WHERE quantity = 'egrid_feed') AS grid_feed_wh,
       max(value) FILTER (WHERE quantity = 'eac')        AS inverter_ac_wh,
       max(value) FILTER (WHERE quantity = 'ea')         AS pv_a_wh,
       max(value) FILTER (WHERE quantity = 'eb')         AS pv_b_wh
FROM history
WHERE resolution = 'day'
GROUP BY 1;

-- month and year rows are stamped on the first day of the period; the current period is partial
CREATE OR REPLACE VIEW energy_monthly AS
SELECT date_trunc('month', ts AT TIME ZONE 'UTC')::date  AS month,
       max(value) FILTER (WHERE quantity = 'eload')      AS load_wh,
       max(value) FILTER (WHERE quantity = 'egrid_load') AS grid_load_wh,
       -min(value) FILTER (WHERE quantity = 'egrid_feed') AS grid_feed_wh,
       max(value) FILTER (WHERE quantity = 'eac')        AS inverter_ac_wh,
       max(value) FILTER (WHERE quantity = 'ea')         AS pv_a_wh,
       max(value) FILTER (WHERE quantity = 'eb')         AS pv_b_wh
FROM history
WHERE resolution = 'month'
GROUP BY 1;

CREATE OR REPLACE VIEW energy_yearly AS
SELECT date_trunc('year', ts AT TIME ZONE 'UTC')::date   AS year,
       max(value) FILTER (WHERE quantity = 'eload')      AS load_wh,
       max(value) FILTER (WHERE quantity = 'egrid_load') AS grid_load_wh,
       -min(value) FILTER (WHERE quantity = 'egrid_feed') AS grid_feed_wh,
       max(value) FILTER (WHERE quantity = 'eac')        AS inverter_ac_wh,
       max(value) FILTER (WHERE quantity = 'ea')         AS pv_a_wh,
       max(value) FILTER (WHERE quantity = 'eb')         AS pv_b_wh
FROM history
WHERE resolution = 'year'
GROUP BY 1;

-- 5-minute averages: power in W, soc as a fraction 0..1.
CREATE OR REPLACE VIEW power_5min AS
SELECT ts,
       max(value) FILTER (WHERE quantity = 'eload')      AS load_w,
       max(value) FILTER (WHERE quantity = 'egrid_load') AS grid_load_w,
       -min(value) FILTER (WHERE quantity = 'egrid_feed') AS grid_feed_w,
       max(value) FILTER (WHERE quantity = 'eac')        AS inverter_ac_w,
       max(value) FILTER (WHERE quantity = 'ea')         AS pv_a_w,
       max(value) FILTER (WHERE quantity = 'eb')         AS pv_b_w,
       max(value) FILTER (WHERE quantity = 'ebat')       AS battery_w,
       max(value) FILTER (WHERE quantity = 'soc')        AS soc
FROM history
WHERE resolution = 'minutes'
GROUP BY ts;
