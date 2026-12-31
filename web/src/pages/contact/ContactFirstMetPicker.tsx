import ReloadDatePreferences from "./ReloadDatePreferences";
import { Spin } from "antd";
import CalendarDatePicker, {
  type CalendarDatePickerValue,
} from "@/components/CalendarDatePicker";
import { useDateFormat, useViewerToday } from "@/utils/dateFormat";

interface ContactFirstMetPickerProps {
  value?: CalendarDatePickerValue;
  onChange?: (value: CalendarDatePickerValue | null) => void;
  timeZone?: string;
}

export default function ContactFirstMetPicker({
  timeZone,
  value,
  onChange,
}: ContactFirstMetPickerProps) {
  const preferences = useDateFormat();
  const today = useViewerToday(timeZone ?? preferences.tz);
  if (!timeZone && preferences.isLoadingError) return <ReloadDatePreferences />;
  if (!timeZone && preferences.isPending) return <Spin size="small" />;

  // Limiting the options alone still lets Today submit the browser's yesterday.
  return (
    <CalendarDatePicker
      value={value}
      onChange={onChange}
      enableDatePrecision
      allowedDatePrecisions={["full", "month", "year"]}
      showToday
      today={today}
      maxDate={today}
    />
  );
}
