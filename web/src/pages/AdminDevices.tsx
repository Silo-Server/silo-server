import { useParams } from "react-router";
import { DeviceList } from "./adminDevices/DeviceList";
import { DevicePage } from "./adminDevices/DevicePage";

/** Every device that has used the server, or the one the URL names. */
export default function AdminDevices() {
  const { userId, deviceId } = useParams<{ userId?: string; deviceId?: string }>();
  if (!deviceId) return <DeviceList />;
  return (
    <DevicePage key={`${userId}:${deviceId}`} userId={Number(userId ?? 0)} deviceId={deviceId} />
  );
}
