// The browser side of the overlay: show each message for a few seconds.
const box = document.querySelector<HTMLDivElement>('#chat')!;

export function show(msg: string, ms = 6000): void {
	const line = document.createElement('p');
	line.textContent = msg; // text, never HTML
	box.append(line);
	setTimeout(() => line.remove(), ms);
}

const events = new EventSource('/events');
events.onmessage = e => show(e.data);
