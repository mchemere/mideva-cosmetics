(async function () {
  const SLOT_TAKEN_MSG = 'Sorry! This appointment slot has already been booked. Please select another available time.';
  const TIME_SLOTS = [
    { value: '08:00', label: '08:00 AM' },
    { value: '09:00', label: '09:00 AM' },
    { value: '10:00', label: '10:00 AM' },
    { value: '11:00', label: '11:00 AM' },
    { value: '12:00', label: '12:00 PM' },
    { value: '13:00', label: '01:00 PM' },
    { value: '14:00', label: '02:00 PM' },
    { value: '15:00', label: '03:00 PM' },
    { value: '16:00', label: '04:00 PM' },
    { value: '17:00', label: '05:00 PM' },
    { value: '18:00', label: '06:00 PM' },
  ];

  const form = document.getElementById('booking-form');
  const alertEl = document.getElementById('booking-alert');
  const serviceSelect = document.getElementById('service_name');
  const serviceIdInput = document.getElementById('service_id');
  const dateInput = document.getElementById('preferred_date');
  const timeSelect = document.getElementById('preferred_time');
  const slotStatus = document.getElementById('slot-status');
  const waBtn = document.getElementById('wa-booking');
  const params = new URLSearchParams(window.location.search);

  const today = new Date().toISOString().split('T')[0];
  if (dateInput) dateInput.min = today;

  let bookedTimes = new Set();
  let availabilitySeq = 0;

  function formatSlotLabel(hhmm) {
    const [hStr, mStr] = hhmm.split(':');
    const h = parseInt(hStr, 10);
    if (Number.isNaN(h) || !mStr) return hhmm;
    const period = h >= 12 ? 'PM' : 'AM';
    const hour12 = ((h + 11) % 12) + 1;
    return `${String(hour12).padStart(2, '0')}:${mStr} ${period}`;
  }

  function resetTimeSelect(message) {
    bookedTimes = new Set();
    timeSelect.innerHTML = '<option value="">Select a date first</option>';
    timeSelect.disabled = true;
    if (slotStatus) slotStatus.textContent = message || 'Choose a date to view available time slots.';
  }

  function renderTimeSlots(takenSet, selectedValue) {
    const previous = selectedValue ?? timeSelect.value;
    timeSelect.innerHTML = '';

    const placeholder = document.createElement('option');
    placeholder.value = '';
    placeholder.textContent = 'Select an available time';
    timeSelect.appendChild(placeholder);

    let availableCount = 0;
    TIME_SLOTS.forEach((slot) => {
      const opt = document.createElement('option');
      const taken = takenSet.has(slot.value);
      opt.value = slot.value;
      opt.disabled = taken;
      opt.textContent = taken ? `${slot.label} (Booked)` : slot.label;
      if (!taken) availableCount++;
      timeSelect.appendChild(opt);
    });

    if (previous && !takenSet.has(previous)) {
      timeSelect.value = previous;
    } else {
      timeSelect.value = '';
      if (previous && takenSet.has(previous)) {
        showAlert(alertEl, 'error', SLOT_TAKEN_MSG);
      }
    }

    timeSelect.disabled = availableCount === 0;
    if (availableCount === 0) {
      placeholder.textContent = 'No available slots on this date';
      if (slotStatus) slotStatus.textContent = 'All time slots on this date are booked. Please select another date.';
      return;
    }

    if (slotStatus) {
      if (takenSet.size === 0) {
        slotStatus.textContent = 'All time slots are currently available for this date.';
      } else {
        const bookedLabels = Array.from(takenSet).map(formatSlotLabel).join(', ');
        slotStatus.textContent = `Unavailable on this date: ${bookedLabels}. Booked slots cannot be selected.`;
      }
    }
  }

  async function refreshAvailability(date) {
    const reqId = ++availabilitySeq;
    if (!date) {
      resetTimeSelect();
      return;
    }
    if (date < today) {
      resetTimeSelect('Please choose today or a future date.');
      return;
    }

    timeSelect.disabled = true;
    if (slotStatus) slotStatus.textContent = 'Checking available time slots...';

    try {
      const res = await apiRequest(`/bookings/availability?date=${encodeURIComponent(date)}`);
      if (reqId !== availabilitySeq) return;
      bookedTimes = new Set(Array.isArray(res.booked_times) ? res.booked_times : []);
      renderTimeSlots(bookedTimes);
    } catch (e) {
      if (reqId !== availabilitySeq) return;
      bookedTimes = new Set();
      renderTimeSlots(bookedTimes);
      if (slotStatus) slotStatus.textContent = 'Could not load slot availability; availability will be checked on submit.';
    }
  }

  let services = [];
  try {
    services = await apiRequest('/services');
    services.forEach(s => {
      const opt = document.createElement('option');
      opt.value = s.name;
      opt.textContent = s.name;
      opt.dataset.id = s.id;
      serviceSelect.appendChild(opt);
    });
  } catch (e) {
    ['Knotless Braids','Normal Braids','Twist-outs','Ghanaian Hairstyles'].forEach(name => {
      const opt = document.createElement('option'); opt.value = name; opt.textContent = name; serviceSelect.appendChild(opt);
    });
  }

  const preService = params.get('service');
  const preId = params.get('service_id');
  if (preService) serviceSelect.value = preService;
  if (preId) serviceIdInput.value = preId;
  serviceSelect.addEventListener('change', () => {
    const sel = serviceSelect.options[serviceSelect.selectedIndex];
    serviceIdInput.value = sel && sel.dataset.id ? sel.dataset.id : '';
  });
  if (preService) serviceSelect.dispatchEvent(new Event('change'));

  if (dateInput) {
    dateInput.addEventListener('change', () => {
      if (alertEl && alertEl.classList.contains('error')) {
        alertEl.className = 'alert';
        alertEl.textContent = '';
      }
      refreshAvailability(dateInput.value);
    });
    if (dateInput.value) {
      refreshAvailability(dateInput.value);
    } else {
      resetTimeSelect();
    }
  }

  function getPayload() {
    const email = document.getElementById('email').value.trim();
    const msg = document.getElementById('message').value.trim();
    const sid = serviceIdInput.value ? parseInt(serviceIdInput.value, 10) : null;
    return {
      customer_name: document.getElementById('customer_name').value.trim(),
      phone_number: document.getElementById('phone_number').value.trim(),
      email: email || null,
      service_id: Number.isInteger(sid) ? sid : null,
      service_name: serviceSelect.value.trim(),
      preferred_date: dateInput.value,
      preferred_time: timeSelect.value,
      message: msg || null,
    };
  }

  function validate(p) {
    if (!p.customer_name) return 'Please enter your name.';
    if (!/^[0-9+\-\s]{7,20}$/.test(p.phone_number)) return 'Please enter a valid phone number.';
    if (p.email && !/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(p.email)) return 'Please enter a valid email address.';
    if (!p.service_name) return 'Please select a hairstyle.';
    if (!p.preferred_date) return 'Please choose a preferred date.';
    if (p.preferred_date < today) return 'Preferred date cannot be in the past.';
    if (!p.preferred_time) return 'Please choose an available time slot.';
    if (bookedTimes.has(p.preferred_time)) return SLOT_TAKEN_MSG;
    return null;
  }

  waBtn.addEventListener('click', () => {
    const p = getPayload();
    const err = validate(p);
    if (err) { showAlert(alertEl, 'error', err); return; }
    const lines = [
      `Hello Gifted Hands, I would like to request a booking.`,
      `Name: ${p.customer_name}`,
      `Phone: ${p.phone_number}`,
      p.email ? `Email: ${p.email}` : null,
      `Hairstyle: ${p.service_name}`,
      `Preferred date: ${p.preferred_date}`,
      `Preferred time: ${p.preferred_time}`,
      p.message ? `Message: ${p.message}` : null,
      `Please let me know if this slot is available.`
    ].filter(Boolean);
    window.open(ghWhatsAppLink(lines.join('\n')), '_blank', 'noopener');
  });

  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const p = getPayload();
    const err = validate(p);
    if (err) { showAlert(alertEl, 'error', err); return; }
    try {
      const res = await apiRequest('/bookings', { method: 'POST', body: JSON.stringify(p) });
      showAlert(alertEl, 'success', res.message || 'Booking request submitted successfully.');
      form.reset();
      serviceIdInput.value = '';
      if (dateInput) dateInput.min = today;
      resetTimeSelect();
    } catch (error) {
      showAlert(alertEl, 'error', error.message || 'Unable to submit booking request.');
      if (p.preferred_date) refreshAvailability(p.preferred_date);
    }
  });
})();
