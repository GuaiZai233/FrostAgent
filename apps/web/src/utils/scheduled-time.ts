function zonedFormatter(timezone: string): Intl.DateTimeFormat {
  // Intl also accepts numeric offset identifiers; the scheduler requires a named zone.
  if (!timezone || /^[+-]/.test(timezone))
    throw new Error('请输入 IANA 时区，例如 Asia/Shanghai 或 UTC。');
  try {
    return new Intl.DateTimeFormat('en-GB', {
      timeZone: timezone,
      calendar: 'iso8601',
      numberingSystem: 'latn',
      hourCycle: 'h23',
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
      timeZoneName: 'shortOffset',
    });
  } catch {
    throw new Error('请输入有效的 IANA 时区，例如 Asia/Shanghai 或 UTC。');
  }
}

export function validateScheduledTimezone(timezone: string): void {
  zonedFormatter(timezone);
}

function zonedParts(formatter: Intl.DateTimeFormat, instant: number) {
  return Object.fromEntries(
    formatter.formatToParts(instant).map(({ type, value }) => [type, value]),
  );
}

function wallTime(parts: ReturnType<typeof zonedParts>): string {
  return `${parts.year.padStart(4, '0')}-${parts.month}-${parts.day}T${parts.hour}:${parts.minute}:${parts.second}`;
}

export function scheduledDateTimeInput(
  value: string,
  timezone: string,
): string {
  return wallTime(zonedParts(zonedFormatter(timezone), Date.parse(value)));
}

export function formatScheduledTime(value: string, timezone: string): string {
  try {
    const parts = zonedParts(zonedFormatter(timezone), Date.parse(value));
    return `${wallTime(parts).replace('T', ' ')} ${parts.timeZoneName.replace('GMT', 'UTC')}`;
  } catch {
    return value;
  }
}

function wallTimeAsUTC(value: string): number {
  const match = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})(?::(\d{2}))?$/.exec(
    value,
  );
  if (!match) return NaN;
  const [, year, month, day, hour, minute, second = '00'] = match;
  const stamp = Date.parse(
    `${year}-${month}-${day}T${hour}:${minute}:${second}Z`,
  );
  // Date.parse normalizes out-of-range values such as February 30.
  if (
    !Number.isFinite(stamp) ||
    new Date(stamp).toISOString().slice(0, 19) !==
      `${year}-${month}-${day}T${hour}:${minute}:${second}` ||
    year === '0000'
  )
    return NaN;
  return stamp;
}

export function scheduledOneOffInstant(
  localValue: string,
  timezone: string,
): string {
  const formatter = zonedFormatter(timezone);
  const local = wallTimeAsUTC(localValue);
  if (!Number.isFinite(local)) throw new Error('请选择有效的执行日期和时间。');

  // Sample both sides of a possible civil-time transition and round-trip each offset.
  // A forward jump yields zero matches; a backward jump yields two distinct instants.
  const day = 86_400_000;
  const matches = new Set<number>();
  for (const sample of [local - day, local, local + day]) {
    const offset =
      wallTimeAsUTC(wallTime(zonedParts(formatter, sample))) - sample;
    const candidate = local - offset;
    if (
      Number.isFinite(candidate) &&
      wallTimeAsUTC(wallTime(zonedParts(formatter, candidate))) === local
    )
      matches.add(candidate);
  }
  if (matches.size === 0)
    throw new Error('时钟调整会跳过此时间，请选择其他时间。');
  if (matches.size !== 1)
    throw new Error(
      '时钟调整会重复此时间，请改用 UTC 指定准确时间，或选择其他时间。',
    );
  return new Date(matches.values().next().value!).toISOString();
}
