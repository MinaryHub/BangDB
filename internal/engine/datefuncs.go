package engine

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/store"
	"github.com/knoxxr/bangdb/internal/value"
)

// Date and time functions as in SQLite. Times are text in "YYYY-MM-DD
// HH:MM:SS" (UTC unless the 'localtime' modifier is used), with a
// resolution of a millisecond and years 0 to 9999.
//
//	date(time, modifiers...)      -> 'YYYY-MM-DD'
//	time(time, modifiers...)      -> 'HH:MM:SS'
//	datetime(time, modifiers...)  -> 'YYYY-MM-DD HH:MM:SS'
//	strftime(format, time, ...)   -> formatted text (see formatTime)
//	julianday(time, ...)          -> REAL
//	unixepoch(time, ...)          -> INTEGER seconds
//	timediff(a, b)                -> '+YYYY-MM-DD HH:MM:SS.SSS', a - b
//
// time is 'now' (the same for a whole statement), an ISO-8601 date/time
// ('2026-10-25', '2026-10-25 13:45', '2026-10-25T13:45:00.123+09:00', ...),
// or a number: a Julian day, or seconds with the 'unixepoch' modifier.
// Modifiers: '+N days' (hours, minutes, seconds, months, years; N may be
// negative or a fraction), '+HH:MM[:SS]', '+YYYY-MM-DD [HH:MM]',
// 'start of day|month|year', 'weekday N', 'unixepoch', 'julianday', 'auto',
// 'localtime', 'utc', 'subsec', and 'ceiling' or 'floor' for a month that
// is too short.

type timeFunc func(now time.Time, args []any) (any, error)

func init() {
	for name, f := range map[string]struct {
		min, max int
		fn       timeFunc
	}{
		"DATE":        {0, -1, func(now time.Time, a []any) (any, error) { return dateFn(now, a, "%F", "%F") }},
		"TIME":        {0, -1, func(now time.Time, a []any) (any, error) { return dateFn(now, a, "%T", "%H:%M:%f") }},
		"DATETIME":    {0, -1, func(now time.Time, a []any) (any, error) { return dateFn(now, a, "%F %T", "%F %H:%M:%f") }},
		"JULIANDAY":   {0, -1, fnJulianDay},
		"UNIXEPOCH":   {0, -1, fnUnixEpoch},
		"STRFTIME":    {1, -1, fnStrftime},
		"TIMEDIFF":    {2, 2, fnTimeDiff},
		"TIME_BUCKET": {2, 3, fnTimeBucket},
	} {
		f := f
		contextFuncs[name] = func(c *compiler, call *sql.Func) (evalFn, error) {
			if err := argCount(call, f.min, f.max); err != nil {
				return nil, err
			}
			args, err := c.compileList(call.Args)
			if err != nil {
				return nil, err
			}
			return func(e *env) (any, error) {
				vals := make([]any, len(args))
				for i, a := range args {
					v, err := a(e)
					if err != nil {
						return nil, err
					}
					vals[i] = v
				}
				return f.fn(e.now(), vals)
			}, nil
		}
	}
}

// fnTimeBucket implements time_bucket(width, t [, unit]): the start of the
// bucket of the given width containing t. For an epoch number t, width is a
// number of the same unit or an interval such as '5 minutes' (unit: 's',
// 'ms' or 'us'; default 's'). For a date/time text t, width is an interval
// and the result is a datetime text.
func fnTimeBucket(now time.Time, a []any) (any, error) {
	if a[0] == nil || a[1] == nil {
		return nil, nil
	}
	unit := "s"
	if len(a) == 3 {
		u, ok := a[2].(string)
		if !ok {
			return nil, fmt.Errorf("bangdb: time_bucket unit must be 's', 'ms' or 'us'")
		}
		unit = strings.ToLower(u)
	}
	width := func(unit string) (int64, error) {
		var w int64
		var err error
		switch x := a[0].(type) {
		case int64:
			w = x
		case float64:
			if x != math.Trunc(x) {
				return 0, fmt.Errorf("bangdb: time_bucket width must be a whole number")
			}
			w = int64(x)
		case string:
			w, err = store.ParseInterval(x, unit)
		default:
			err = fmt.Errorf("bangdb: invalid time_bucket width")
		}
		if err == nil && w <= 0 {
			err = fmt.Errorf("bangdb: time_bucket width must be positive")
		}
		return w, err
	}
	floor := func(t, w int64) int64 {
		b := t - t%w
		if t%w < 0 {
			b -= w
		}
		return b
	}
	switch t := a[1].(type) {
	case int64:
		w, err := width(unit)
		if err != nil {
			return nil, err
		}
		return floor(t, w), nil
	case float64:
		w, err := width(unit)
		if err != nil {
			return nil, err
		}
		return math.Floor(t/float64(w)) * float64(w), nil
	case string:
		tm, ok := parseBucketTime(now, t)
		if !ok {
			return nil, nil
		}
		w, err := width("us")
		if err != nil {
			return nil, err
		}
		us := floor(tm.UnixMicro(), w)
		out := time.UnixMicro(us).UTC()
		if us%1e6 == 0 {
			return out.Format("2006-01-02 15:04:05"), nil
		}
		return strings.TrimRight(out.Format("2006-01-02 15:04:05.000000"), "0"), nil
	}
	return nil, nil
}

const (
	dayMs   = 86400000
	epochJD = 210866760000000 // the Unix epoch as a Julian day, in milliseconds
	maxJD   = 464269060799999 // 9999-12-31 23:59:59.999
)

// sqlTime is a point in time while the modifiers are applied to it.
type sqlTime struct {
	ms     int64   // Julian day in milliseconds
	raw    float64 // the number the time was given as
	isRaw  bool    // raw may still be reinterpreted by 'unixepoch' and others
	valid  bool    // ms is set
	local  bool    // ms is local time
	subsec bool    // show fractions of a second
	over   int64   // days by which the last month or year step ran over the month's end
}

func (t *sqlTime) time() time.Time { return time.UnixMilli(t.ms - epochJD).UTC() }

func (t *sqlTime) set(tm time.Time) { t.ms, t.valid, t.isRaw = tm.UnixMilli()+epochJD, true, false }

func (t *sqlTime) setNumber(f float64) {
	t.raw, t.isRaw = f, true
	if f >= 0 && f < 5373484.5 {
		t.ms, t.valid = int64(f*dayMs+0.5), true
	}
}

func (t *sqlTime) setUnix(sec float64) bool {
	r := sec*1000 + epochJD
	if !(r >= 0 && r <= maxJD) {
		return false
	}
	t.ms, t.valid, t.isRaw = int64(r+0.5), true, false
	return true
}

// evalTime reads a time and its modifiers. ok=false means the result is NULL
// (missing or invalid input).
func evalTime(now time.Time, a []any) (*sqlTime, bool) {
	t := &sqlTime{}
	if len(a) == 0 {
		t.set(now)
		return t, true
	}
	switch v := a[0].(type) {
	case nil:
		return nil, false
	case int64, float64, value.Decimal:
		t.setNumber(toFloat(v))
	default:
		if !t.parse(now, strings.TrimSpace(value.ToString(v))) {
			return nil, false
		}
	}
	for i, m := range a[1:] {
		if m == nil || !t.modify(strings.ToLower(strings.TrimSpace(value.ToString(m))), i == 0) {
			return nil, false
		}
	}
	return t, t.valid && t.ms >= 0 && t.ms <= maxJD
}

func (t *sqlTime) parse(now time.Time, s string) bool {
	if tm, _, ok := parseDateTime(s); ok {
		t.set(tm)
		return true
	}
	switch strings.ToLower(s) {
	case "now":
		t.set(now)
		return true
	case "subsec", "subsecond":
		t.set(now)
		t.subsec = true
		return true
	}
	n, ok := value.ParseNumber(s)
	if ok {
		t.setNumber(toFloat(n))
	}
	return ok
}

// digits reads a number of n digits in [lo, hi] at the start of s.
func digits(s string, n, lo, hi int) (int, bool) {
	if len(s) < n {
		return 0, false
	}
	v := 0
	for i := 0; i < n; i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		v = v*10 + int(s[i]-'0')
	}
	return v, v >= lo && v <= hi
}

// parseDateTime parses [-]YYYY-MM-DD, HH:MM[:SS[.SSS]] or both, separated by
// spaces or a T, with an optional time zone (Z or ±HH:MM) after the time;
// rest is the time of day alone.
func parseDateTime(s string) (tm time.Time, rest time.Duration, ok bool) {
	y, m, d := 2000, 1, 1
	z := strings.TrimPrefix(s, "-")
	if yy, ok := digits(z, 4, 0, 9999); ok && len(z) >= 10 && z[4] == '-' && z[7] == '-' {
		mm, ok1 := digits(z[5:], 2, 1, 12)
		dd, ok2 := digits(z[8:], 2, 1, 31)
		if !ok1 || !ok2 {
			return tm, 0, false
		}
		y, m, d = yy, mm, dd
		if z != s {
			y = -y
		}
		s = strings.TrimLeft(z[10:], " \t\r\nT")
		if s == "" {
			return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC), 0, strings.Trim(z[10:], " \t\r\nT") == ""
		}
	}
	rest, zone, ok := parseClock(s)
	return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC).Add(rest - zone), rest, ok
}

// parseClock parses HH:MM[:SS[.SSS]] and a time zone.
func parseClock(s string) (clock, zone time.Duration, ok bool) {
	h, ok1 := digits(s, 2, 0, 24)
	if !ok1 || len(s) < 5 || s[2] != ':' {
		return 0, 0, false
	}
	m, ok2 := digits(s[3:], 2, 0, 59)
	if !ok2 {
		return 0, 0, false
	}
	clock = time.Duration(h)*time.Hour + time.Duration(m)*time.Minute
	s = s[5:]
	if strings.HasPrefix(s, ":") {
		sec, ok := digits(s[1:], 2, 0, 59)
		if !ok {
			return 0, 0, false
		}
		clock += time.Duration(sec) * time.Second
		s = s[3:]
		if len(s) > 1 && s[0] == '.' && s[1] >= '0' && s[1] <= '9' {
			n := 1
			for n < len(s) && s[n] >= '0' && s[n] <= '9' {
				n++
			}
			f, _ := strconv.ParseFloat("0"+s[:n], 64)
			clock += time.Duration(math.Min(f, 0.999)*1000+0.5) * time.Millisecond
			s = s[n:]
		}
	}
	s = strings.TrimLeft(s, " \t\r\n")
	switch {
	case s == "":
		return clock, 0, true
	case s == "Z" || s == "z":
		return clock, 0, true
	case s[0] == '+' || s[0] == '-':
		h, ok1 := digits(s[1:], 2, 0, 14)
		if !ok1 || len(s) < 6 || s[3] != ':' || strings.TrimSpace(s[6:]) != "" {
			return 0, 0, false
		}
		m, ok2 := digits(s[4:], 2, 0, 59)
		zone = time.Duration(h)*time.Hour + time.Duration(m)*time.Minute
		if s[0] == '-' {
			zone = -zone
		}
		return clock, zone, ok2
	}
	return 0, 0, false
}

func daysIn(y int, m time.Month) int { return time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day() }

// addMonths moves t by whole months. The day of the month stays the same
// even if the month is too short for it; it then runs over into the next
// one, which 'floor' can undo.
func (t *sqlTime) addMonths(n int) {
	tm := t.time()
	months := tm.Year()*12 + int(tm.Month()) - 1 + n
	y, m := months/12, months%12
	if m < 0 {
		y, m = y-1, m+12
	}
	month := time.Month(m + 1)
	t.over = int64(max(0, tm.Day()-daysIn(y, month)))
	t.set(time.Date(y, month, tm.Day(), tm.Hour(), tm.Minute(), tm.Second(), tm.Nanosecond(), time.UTC))
}

// timeUnits are the units of a '+N unit' modifier: seconds per unit, and
// the largest N.
var timeUnits = map[string][2]float64{"second": {1, 4.6427e+14}, "minute": {60, 7.7379e+12}, "hour": {3600, 1.2897e+11},
	"day": {86400, 5373485}, "month": {2592000, 176546}, "year": {31536000, 14713}}

// modify applies modifier m (in lower case). It returns false if m is not
// valid.
func (t *sqlTime) modify(m string, first bool) bool {
	switch m {
	case "auto": // a number that cannot be a Julian day is a Unix time
		if !first {
			return false
		}
		if t.isRaw && !t.valid {
			return t.raw >= -210866760000 && t.raw <= 253402300799 && t.setUnix(t.raw)
		}
		t.isRaw = false
		return true
	case "julianday":
		if !first || !t.valid || !t.isRaw {
			return false
		}
		t.isRaw = false
		return true
	case "unixepoch":
		return first && t.isRaw && t.setUnix(t.raw)
	case "subsec", "subsecond":
		t.subsec = true
		return true
	}
	if !t.valid {
		return false
	}
	t.isRaw = false
	over := t.over
	t.over = 0
	day := func(y int, m time.Month, d int) bool {
		t.set(time.Date(y, m, d, 0, 0, 0, 0, time.UTC))
		return true
	}
	switch m {
	case "ceiling":
		return true
	case "floor":
		t.ms -= over * dayMs
		return true
	case "localtime":
		if !t.local {
			_, off := t.time().Local().Zone()
			t.ms += int64(off) * 1000
		}
		t.local = true
		return true
	case "utc":
		if t.local {
			tm := t.time()
			t.set(time.Date(tm.Year(), tm.Month(), tm.Day(), tm.Hour(), tm.Minute(), tm.Second(), tm.Nanosecond(), time.Local))
		}
		t.local = false
		return true
	case "start of day", "start of month", "start of year":
		tm := t.time()
		switch m {
		case "start of day":
			return day(tm.Year(), tm.Month(), tm.Day())
		case "start of month":
			return day(tm.Year(), tm.Month(), 1)
		}
		return day(tm.Year(), 1, 1)
	}
	if rest, ok := strings.CutPrefix(m, "weekday "); ok {
		n, ok := value.ParseNumber(rest)
		f := toFloat(n)
		if !ok || f < 0 || f >= 7 || f != math.Trunc(f) {
			return false
		}
		t.ms += int64((int(f)-int(t.time().Weekday())+7)%7) * dayMs
		return true
	}
	if m == "" || !(m[0] == '+' || m[0] == '-' || m[0] >= '0' && m[0] <= '9') {
		return false
	}
	return t.shift(m)
}

// shift applies '±N unit', '±HH:MM[:SS]' or '±YYYY-MM-DD [HH:MM]'.
func (t *sqlTime) shift(m string) bool {
	sign, rest := int64(1), m
	if m[0] == '+' || m[0] == '-' {
		rest = m[1:]
		if m[0] == '-' {
			sign = -1
		}
		if y, ok := digits(rest, 4, 0, 9999); ok && len(rest) >= 10 && rest[4] == '-' {
			mo, ok1 := digits(rest[5:], 2, 0, 11)
			d, ok2 := digits(rest[8:], 2, 0, 30)
			if !ok1 || !ok2 || rest[7] != '-' {
				return false
			}
			t.addMonths(int(sign) * (y*12 + mo))
			t.ms += sign * int64(d) * dayMs
			if rest = strings.TrimLeft(rest[10:], " "); rest == "" {
				return true
			}
		}
	}
	if len(rest) > 2 && rest[2] == ':' {
		clock, zone, ok := parseClock(rest)
		t.ms += sign * (clock - zone).Milliseconds()
		return ok
	}
	num, unit, ok := strings.Cut(m, " ")
	n, isNum := value.ParseNumber(num)
	u, known := timeUnits[strings.TrimSuffix(strings.TrimSpace(unit), "s")]
	if !ok || !isNum || !known {
		return false
	}
	f := toFloat(n)
	if !(f > -u[1] && f < u[1]) {
		return false
	}
	switch strings.TrimSuffix(strings.TrimSpace(unit), "s") {
	case "month":
		t.addMonths(int(f))
		f -= math.Trunc(f)
	case "year":
		t.addMonths(12 * int(f))
		f -= math.Trunc(f)
	}
	t.ms += int64(f*1000*u[0] + math.Copysign(0.5, f))
	return true
}

func dateFn(now time.Time, a []any, format, subsec string) (any, error) {
	t, ok := evalTime(now, a)
	if !ok {
		return nil, nil
	}
	if t.subsec {
		format = subsec
	}
	return formatTime(t, format)
}

func (t *sqlTime) julianDay() float64 { return float64(t.ms) / dayMs }

func fnJulianDay(now time.Time, a []any) (any, error) {
	t, ok := evalTime(now, a)
	if !ok {
		return nil, nil
	}
	return t.julianDay(), nil
}

func fnUnixEpoch(now time.Time, a []any) (any, error) {
	t, ok := evalTime(now, a)
	switch {
	case !ok:
		return nil, nil
	case t.subsec:
		return float64(t.ms-epochJD) / 1000, nil
	}
	return t.ms/1000 - epochJD/1000, nil
}

func fnStrftime(now time.Time, a []any) (any, error) {
	if a[0] == nil {
		return nil, nil
	}
	t, ok := evalTime(now, a[1:])
	if !ok {
		return nil, nil
	}
	return formatTime(t, value.ToString(a[0]))
}

// formatTime formats t as strftime does:
//
//	%Y %m %d %H %M %S  year, month, day, hour, minute, second
//	%f  seconds with fraction SS.SSS       %e  day, space-padded
//	%k %I %l  hour: space-padded, 12-hour, 12-hour space-padded
//	%p %P  AM or PM, am or pm              %j  day of the year
//	%F %R %T  YYYY-MM-DD, HH:MM, HH:MM:SS  %J  Julian day
//	%s  seconds since 1970                 %w %u  weekday 0-6 or 1-7 (Sunday is 0 or 7)
//	%W %U  week of the year from Monday or Sunday
//	%G %g %V  ISO 8601 year, its last two digits, and week
func formatTime(t *sqlTime, format string) (any, error) {
	tm := t.time()
	year := func(y int) string {
		if y < 0 {
			return fmt.Sprintf("-%04d", -y)
		}
		return fmt.Sprintf("%04d", y)
	}
	hour12 := (tm.Hour()+11)%12 + 1
	var sb strings.Builder
	for i := 0; i < len(format); i++ {
		c := format[i]
		if c != '%' || i+1 == len(format) {
			sb.WriteByte(c)
			continue
		}
		i++
		switch format[i] {
		case 'Y':
			sb.WriteString(year(tm.Year()))
		case 'm':
			fmt.Fprintf(&sb, "%02d", int(tm.Month()))
		case 'd':
			fmt.Fprintf(&sb, "%02d", tm.Day())
		case 'e':
			fmt.Fprintf(&sb, "%2d", tm.Day())
		case 'F':
			fmt.Fprintf(&sb, "%s-%02d-%02d", year(tm.Year()), int(tm.Month()), tm.Day())
		case 'H':
			fmt.Fprintf(&sb, "%02d", tm.Hour())
		case 'k':
			fmt.Fprintf(&sb, "%2d", tm.Hour())
		case 'I':
			fmt.Fprintf(&sb, "%02d", hour12)
		case 'l':
			fmt.Fprintf(&sb, "%2d", hour12)
		case 'M':
			fmt.Fprintf(&sb, "%02d", tm.Minute())
		case 'S':
			fmt.Fprintf(&sb, "%02d", tm.Second())
		case 'f':
			fmt.Fprintf(&sb, "%02d.%03d", tm.Second(), tm.Nanosecond()/1e6)
		case 'R':
			fmt.Fprintf(&sb, "%02d:%02d", tm.Hour(), tm.Minute())
		case 'T':
			fmt.Fprintf(&sb, "%02d:%02d:%02d", tm.Hour(), tm.Minute(), tm.Second())
		case 'p':
			sb.WriteString(tm.Format("PM"))
		case 'P':
			sb.WriteString(tm.Format("pm"))
		case 'j':
			fmt.Fprintf(&sb, "%03d", tm.YearDay())
		case 'w':
			fmt.Fprintf(&sb, "%d", int(tm.Weekday()))
		case 'u':
			fmt.Fprintf(&sb, "%d", (int(tm.Weekday())+6)%7+1)
		case 'W':
			fmt.Fprintf(&sb, "%02d", (tm.YearDay()+6-(int(tm.Weekday())+6)%7)/7)
		case 'U':
			fmt.Fprintf(&sb, "%02d", (tm.YearDay()+6-int(tm.Weekday()))/7)
		case 'G', 'g', 'V':
			y, w := tm.ISOWeek()
			switch format[i] {
			case 'G':
				sb.WriteString(year(y))
			case 'g':
				fmt.Fprintf(&sb, "%02d", max(y, -y)%100)
			default:
				fmt.Fprintf(&sb, "%02d", w)
			}
		case 's':
			if t.subsec {
				fmt.Fprintf(&sb, "%.3f", float64(t.ms-epochJD)/1000)
			} else {
				fmt.Fprintf(&sb, "%d", t.ms/1000-epochJD/1000)
			}
		case 'J':
			sb.WriteString(strconv.FormatFloat(t.julianDay(), 'g', 16, 64))
		case '%':
			sb.WriteByte('%')
		default:
			return nil, fmt.Errorf("bangdb: strftime: unknown format %%%c", format[i])
		}
	}
	return sb.String(), nil
}

// fnTimeDiff returns what has to be added to the second time to get the
// first, in years, months, days and a time of day.
func fnTimeDiff(now time.Time, a []any) (any, error) {
	t1, ok1 := evalTime(now, a[:1])
	t2, ok2 := evalTime(now, a[1:])
	if !ok1 || !ok2 {
		return nil, nil
	}
	sign := 1
	if t1.ms < t2.ms {
		sign = -1
	}
	end, start := t1.time(), t2.time()
	// The largest number of months that does not pass t1.
	months := sign * ((end.Year()-start.Year())*12 + int(end.Month()) - int(start.Month()))
	at := func(months int) int64 {
		t := *t2
		t.addMonths(sign * months)
		return t.ms
	}
	if months < 0 {
		months = 0
	}
	for months > 0 && int64(sign)*(t1.ms-at(months)) < 0 {
		months--
	}
	rest := int64(sign) * (t1.ms - at(months))
	c := '+'
	if sign < 0 {
		c = '-'
	}
	ms := rest % dayMs
	return fmt.Sprintf("%c%04d-%02d-%02d %02d:%02d:%02d.%03d", c, months/12, months%12, rest/dayMs,
		ms/3600000, ms/60000%60, ms/1000%60, ms%1000), nil
}

var timeLayouts = []string{
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04",
	"2006-01-02T15:04",
	"2006-01-02",
	"15:04:05.999999999",
	"15:04:05",
	"15:04",
	time.RFC3339Nano,
}

// parseBucketTime parses the time of time_bucket, which keeps microseconds.
func parseBucketTime(now time.Time, s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if strings.EqualFold(s, "now") {
		return now, true
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	for _, l := range timeLayouts {
		if t, err := time.ParseInLocation(l, s, time.UTC); err == nil {
			if !strings.Contains(l, "2006") { // time only: date 2000-01-01, like SQLite
				t = t.AddDate(2000, 0, 0)
			}
			return t, true
		}
	}
	return time.Time{}, false
}
