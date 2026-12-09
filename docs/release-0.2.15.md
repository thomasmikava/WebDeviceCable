# WebDeviceCable 0.2.15

- Set optional concurrency limits for the device, each AI program profile, and each app. The device starts with four slots, and profile and app limits start unset.
- Change the maximum time requests can spend in the queue under Settings. The queue wait defaults to 10 minutes and starts after any required approval.
- Lower a slot limit while requests are running. Existing work can finish while new requests wait for capacity.
