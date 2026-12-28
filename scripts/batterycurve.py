#!/usr/bin/env python3
"""Finds the typical discharge curve of the batteries of the wireless thermometers, for batteryCurve in battery.go.

It reads the last battery level of each day of every wireless thermometer table, splits each thermometer's levels into batteries
at every rise of 10 points or more from one day to the next, and for the batteries that ran down, prints for every 5 percent:
  elapsed    the median days since a new battery that it takes to reach the level (batteries that began at 95 percent or more),
  remaining  the median days from the level until it reaches 2 percent (every battery that passed through the level).

Read only. Needs pg8000 (pip install pg8000). Usage:
  batterycurve.py --host HOST --database DB --user USER --password-file FILE [--port 5432] [--exclude patio,...] [--backtest]

With --backtest it tests how well the curve predicts, instead of printing it: for each battery that ran from full to empty, the curve
is found from all the others (so the battery is not in the curve that predicts it), and the days left it gives at each checkpoint
level are compared to the days that were actually left. The same is done for a straight line through the last 45 days, the way the
estimate was first made, for comparison. Each line is the mean absolute error in days, and the bias (positive is too long).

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
    parser.add_argument("--backtest", action="store_true", help="test the predictions on the batteries that ran down, leaving each out")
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

    if args.backtest:
        backtest(lives)
    else:
        print_curve(lives)


def reach(life, level):
    """The first day the life is at or below the level, or None."""
    return next((d for d, l in life if l <= level), None)


def ran_down(lives):
    """The lives that began at a full level and ran to empty."""
    return [life for life in lives if life[0][1] >= FULL_START and reach(life, EMPTY) is not None]


def remaining_after(lives, level):
    """The days left from the level, of each life that passed through it and ran to empty."""
    return [reach(l, EMPTY) - reach(l, level) for l in lives
            if l[0][1] >= level and reach(l, EMPTY) is not None and reach(l, level) is not None]


def print_curve(lives):
    full = ran_down(lives)
    print(f"{len(full)} batteries ran from full to empty, in days: {sorted(reach(l, EMPTY) for l in full)}")
    print("level  elapsed  remaining  (batteries)")

    for level in range(100, -1, -5):
        elapsed = [reach(l, level) for l in full if reach(l, level) is not None]
        remaining = remaining_after(lives, level)

        if elapsed and remaining:
            print(f"{level:>5}  {statistics.median(elapsed):>7.0f}  {statistics.median(remaining):>9.0f}  ({len(remaining)})")


def line_prediction(life, day, window=45):
    """Days left from a straight line through the levels of the last window days up to the day, or None if it does not fall."""
    points = [(d, l) for d, l in life if day - window <= d <= day]

    if len(points) < 4 or points[-1][0] - points[0][0] < 7:
        return None

    n = len(points)
    sx = sum(d for d, _ in points)
    sy = sum(l for _, l in points)
    sxy = sum(d * l for d, l in points)
    sxx = sum(d * d for d, _ in points)
    denominator = n * sxx - sx * sx

    if denominator == 0:
        return None

    slope = (n * sxy - sx * sy) / denominator

    if slope >= 0:
        return None

    return max((points[-1][1] - EMPTY) / -slope, 0)


def backtest(lives):
    full = ran_down(lives)
    print(f"{len(full)} batteries ran from full to empty; each is left out of the curve that predicts it")
    print("level   n   curve: mean abs, bias    line of last 45 days: mean abs, bias (days)")

    for level in (90, 80, 70, 60, 50, 40, 30, 20, 10):
        by_curve, by_line = [], []

        for life in full:
            at = reach(life, level)

            if at is None:
                continue

            actual = reach(life, EMPTY) - at
            others = remaining_after([l for l in lives if l is not life], level)

            if others:
                by_curve.append(statistics.median(others) - actual)

            guess = line_prediction(life, at)

            if guess is not None:
                by_line.append(guess - actual)

        def describe(errors):
            if not errors:
                return "      n/a"

            return f"{sum(abs(e) for e in errors) / len(errors):5.0f}, {sum(errors) / len(errors):+5.0f}"

        print(f"{level:>5}  {len(by_curve):>2}   {describe(by_curve):>22}    {describe(by_line):>22}")


if __name__ == "__main__":
    main()
