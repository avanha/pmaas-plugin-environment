#!/usr/bin/env python3
"""Finds the typical discharge curve of the batteries of the wireless thermometers, for batteryCurve in battery.go.

It reads the last battery level of each day of every wireless thermometer table, splits each thermometer's levels into batteries
at every rise of 10 points or more from one day to the next, and for the batteries that ran down, prints for every 5 percent:
  elapsed    the median days since a new battery that it takes to reach the level (batteries that began at 95 percent or more),
  remaining  the median days from the level until it reaches 2 percent (every battery that passed through the level).

Read only. Needs pg8000 (pip install pg8000). Usage:
  batterycurve.py --host HOST --database DB --user USER --password-file FILE [--port 5432] [--exclude patio,...]

The password file holds the password alone on its first line. Batteries of another kind (lithium, rechargeable) behave differently,
so name their thermometers with --exclude, or the curve is of a mix.
"""
import argparse
import statistics

import pg8000.native

RENEWAL_RISE = 10
EMPTY = 2
FULL_START = 95


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--host", required=True)
    parser.add_argument("--port", type=int, default=5432)
    parser.add_argument("--database", required=True)
    parser.add_argument("--user", required=True)
    parser.add_argument("--password-file", required=True)
    parser.add_argument("--exclude", default="", help="comma separated thermometer names, without the wirelessthermometer_ prefix")
    args = parser.parse_args()

    with open(args.password_file) as f:
        password = f.readline().rstrip("\n")

    excluded = {name for name in args.exclude.split(",") if name}
    con = pg8000.native.Connection(args.user, host=args.host, port=args.port, database=args.database, password=password, timeout=30)
    con.run("SET default_transaction_read_only = on")

    tables = [r[0] for r in con.run("select table_name from information_schema.tables where table_name like 'wirelessthermometer\\_%' order by 1")]
    lives = []

    for table in tables:
        name = table[len("wirelessthermometer_"):]

        if name in excluded:
            continue

        rows = con.run(f"select date_trunc('day', lastupdatetime)::date, (array_agg(batterylevel order by lastupdatetime desc))[1] "
                       f"from {table} where batterylevel is not null group by 1 order by 1")
        days = [(r[0], float(r[1])) for r in rows]

        if not days:
            continue

        segments, current = [], [days[0]]

        for before, after in zip(days, days[1:]):
            if after[1] - before[1] >= RENEWAL_RISE:
                segments.append(current)
                current = [after]
            else:
                current.append(after)

        # The last one is still running, so its end is not known.
        segments.append(current)

        for index, segment in enumerate(segments):
            if index < len(segments) - 1:
                lives.append([((d - segment[0][0]).days, level) for d, level in segment])

    def reach(life, level):
        return next((d for d, l in life if l <= level), None)

    full = [life for life in lives if life[0][1] >= FULL_START and reach(life, EMPTY) is not None]
    print(f"{len(full)} batteries ran from full to empty, in days: {sorted(reach(l, EMPTY) for l in full)}")
    print("level  elapsed  remaining  (batteries)")

    for level in range(100, -1, -5):
        elapsed = [reach(l, level) for l in full if reach(l, level) is not None]
        remaining = [reach(l, EMPTY) - reach(l, level) for l in lives if l[0][1] >= level and reach(l, EMPTY) is not None and reach(l, level) is not None]

        if elapsed and remaining:
            print(f"{level:>5}  {statistics.median(elapsed):>7.0f}  {statistics.median(remaining):>9.0f}  ({len(remaining)})")


if __name__ == "__main__":
    main()
